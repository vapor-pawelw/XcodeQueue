package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"xcodequeue/internal/ports"
)

const (
	// DefaultLogLimit bounds the bytes kept on disk for one job.
	DefaultLogLimit int64 = 16 << 20
	// DefaultTailLimit bounds the bytes Tail returns.
	DefaultTailLimit = 1 << 20

	logsDirName = "logs"
)

// LogPath returns the current log segment for a job:
// <StateDir>/logs/<JobID>.log. When the log reaches half of its limit the
// segment is renamed to <JobID>.log.1, replacing an older one, so the two files
// together stay within the limit and always retain the most recent output.
func LogPath(loc ports.LogLocation) (string, error) {
	if !filepath.IsAbs(loc.StateDir) {
		return "", fmt.Errorf("log state directory %q is not absolute", loc.StateDir)
	}
	id := loc.JobID
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") {
		return "", fmt.Errorf("invalid job ID %q for a log name", id)
	}
	return filepath.Join(loc.StateDir, logsDirName, id+".log"), nil
}

// Logs reads captured output. The zero value uses DefaultTailLimit.
type Logs struct {
	MaxBytes int
}

var (
	_ ports.Logs        = Logs{}
	_ ports.LogFollower = Logs{}
)

// Tail returns up to lines trailing lines, limited to MaxBytes. If the byte
// limit cuts through a line, drop the partial leading line unless it is the
// only content.
func (l Logs) Tail(ctx context.Context, loc ports.LogLocation, lines int) ([]byte, error) {
	stream, err := l.stream(loc, lines)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return stream.tail(ctx)
}

// Each descriptor pins its file identity through rename and unlink. info.Size()
// is the end of the bytes in this snapshot, not a moving EOF.
type logSegment struct {
	file *os.File
	info fs.FileInfo
}

func openSegment(path string) (*logSegment, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("log %s is not a regular file", path)
	}
	return &logSegment{file: f, info: info}, nil
}

type logWindow struct {
	older, newest *logSegment
}

func (w *logWindow) close() {
	if w.older != nil {
		w.older.file.Close()
	}
	if w.newest != nil {
		w.newest.file.Close()
	}
}

// openWindow pins a consistent pair, including the rename-before-create
// window when only .1 exists. A positive limit permits skipping .1 entirely
// when a bounded tail fits inside the current segment.
func openWindow(ctx context.Context, path string, limit int) (logWindow, error) {
	for range 8 {
		if err := ctx.Err(); err != nil {
			return logWindow{}, err
		}
		current, err := openSegment(path)
		if err != nil {
			return logWindow{}, err
		}
		if current != nil && limit > 0 && current.info.Size() > int64(limit) {
			return logWindow{newest: current}, nil
		}
		older, err := openSegment(path + ".1")
		if err != nil {
			if current != nil {
				current.file.Close()
			}
			return logWindow{}, err
		}
		if current == nil {
			if older == nil {
				return logWindow{}, ports.ErrLogUnavailable
			}
			return logWindow{newest: older}, nil
		}
		if older == nil {
			return logWindow{newest: current}, nil
		}
		// If rotation raced the two opens, .1 could be the same file
		// as current, or even a newer one. Retry before reading either.
		w := logWindow{older: older, newest: current}
		info, err := os.Lstat(path)
		if err == nil && os.SameFile(info, current.info) {
			if os.SameFile(older.info, current.info) {
				w.close()
				return logWindow{}, fmt.Errorf("log %s and its rotated segment are the same file", path)
			}
			return w, nil
		}
		w.close()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return logWindow{}, err
		}
	}
	return logWindow{}, fmt.Errorf("log %s kept rotating while opening its segments. Retry xq logs", path)
}

func (w logWindow) tail(limit, lines int) ([]byte, error) {
	n := min(w.newest.info.Size(), int64(limit))
	var prior int64
	if w.older != nil {
		prior = min(w.older.info.Size(), int64(limit)-n)
	}
	buf := make([]byte, prior+n)
	first := w.newest
	offset := first.info.Size() - n
	if _, err := first.file.ReadAt(buf[prior:], offset); err != nil {
		return nil, err
	}
	if w.older != nil {
		first = w.older
		offset = first.info.Size() - prior
		if _, err := first.file.ReadAt(buf[:prior], offset); err != nil {
			return nil, err
		}
	}
	// A byte limit that falls exactly after a newline keeps the first
	// complete line, even when the newline was in the other segment.
	truncated := false
	if offset > 0 {
		var before [1]byte
		if _, err := first.file.ReadAt(before[:], offset-1); err != nil {
			return nil, err
		}
		truncated = before[0] != '\n'
	}
	return lastLines(buf, lines, truncated), nil
}

func lastLines(data []byte, lines int, truncated bool) []byte {
	if truncated {
		if i := bytes.IndexByte(data, '\n'); i >= 0 && i < len(data)-1 {
			data = data[i+1:]
		}
	}
	end := len(data)
	search := data
	if len(search) > 0 && search[len(search)-1] == '\n' {
		search = search[:len(search)-1]
	}
	for found := 0; ; found++ {
		i := bytes.LastIndexByte(search, '\n')
		if i < 0 {
			return data[:end]
		}
		if found == lines-1 {
			return data[i+1 : end]
		}
		search = search[:i]
	}
}

// logWriter appends child output to a private, bounded, two-segment log.
// Write never fails or blocks on disk errors, so a full disk cannot stall the
// child on a full pipe. The first error is kept for the result diagnostic.
type logWriter struct {
	mu      sync.Mutex
	path    string
	segment int64
	f       *os.File
	size    int64
	err     error
}

func createLog(loc ports.LogLocation, limit int64) (*logWriter, error) {
	path, err := LogPath(loc)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = DefaultLogLimit
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("restrict log directory: %w", err)
	}
	// Exclusive creation keeps any evidence from an earlier launch attempt.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create job log: %w", err)
	}
	return &logWriter{path: path, segment: max(limit/2, 1), f: f}, nil
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.write(p)
	return len(p), nil
}

// note records a supervisor message, which is distinguishable by its prefix.
func (w *logWriter) note(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.write([]byte("[xq] " + fmt.Sprintf(format, args...) + "\n"))
}

func (w *logWriter) write(p []byte) {
	for len(p) > 0 && w.err == nil {
		if w.size >= w.segment {
			w.rotate()
			continue
		}
		chunk := p[:min(int64(len(p)), w.segment-w.size)]
		n, err := w.f.Write(chunk)
		w.size += int64(n)
		p = p[n:]
		if err != nil {
			w.err = fmt.Errorf("write job log: %w", err)
		}
	}
}

func (w *logWriter) rotate() {
	if err := w.f.Close(); err != nil {
		w.err = fmt.Errorf("rotate job log: %w", err)
		return
	}
	if err := os.Rename(w.path, w.path+".1"); err != nil {
		w.err = fmt.Errorf("rotate job log: %w", err)
		return
	}
	f, err := os.OpenFile(w.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		w.err = fmt.Errorf("rotate job log: %w", err)
		return
	}
	w.f, w.size = f, 0
}

func (w *logWriter) close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f != nil {
		if err := w.f.Close(); err != nil && w.err == nil && !errors.Is(err, os.ErrClosed) {
			w.err = fmt.Errorf("close job log: %w", err)
		}
	}
	return w.err
}
