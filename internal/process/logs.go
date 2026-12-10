package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

var _ ports.Logs = Logs{}

// Tail returns up to lines complete trailing lines, limited to MaxBytes. If the
// byte limit cuts through a line, the partial leading line is dropped unless it
// is the only content.
func (l Logs) Tail(ctx context.Context, loc ports.LogLocation, lines int) ([]byte, error) {
	if lines < 1 {
		return nil, fmt.Errorf("tail lines must be at least 1, got %d", lines)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := LogPath(loc)
	if err != nil {
		return nil, err
	}
	limit := l.MaxBytes
	if limit <= 0 {
		limit = DefaultTailLimit
	}
	// Read the current segment first: a rotation in between can then only
	// lose or repeat a boundary, never reorder output.
	current, curTruncated, curErr := readTail(path, limit)
	if curErr != nil && !errors.Is(curErr, fs.ErrNotExist) {
		return nil, curErr
	}
	data := current
	truncated := curTruncated
	if !curTruncated {
		older, oldTruncated, oldErr := readTail(path+".1", limit-len(current))
		switch {
		case oldErr == nil:
			data = append(older, current...)
			truncated = oldTruncated
		case !errors.Is(oldErr, fs.ErrNotExist):
			return nil, oldErr
		case errors.Is(curErr, fs.ErrNotExist):
			return nil, ports.ErrLogUnavailable
		}
	}
	return lastLines(data, lines, truncated), nil
}

// readTail reads at most limit trailing bytes and reports whether the file had more.
func readTail(path string, limit int) ([]byte, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("log %s is not a regular file", path)
	}
	size := info.Size()
	if limit <= 0 {
		return nil, size > 0, nil
	}
	start := max(size-int64(limit), 0)
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && err != io.EOF {
		return nil, false, err
	}
	return buf[:n], start > 0, nil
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
