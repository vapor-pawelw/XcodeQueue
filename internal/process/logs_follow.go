package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"xcodequeue/internal/ports"
)

// Follow creates an independent reader. The first Drain fixes both the
// bounded history and the exact file position from which to follow.
func (l Logs) Follow(loc ports.LogLocation, lines int) (ports.LogStream, error) {
	stream, err := l.stream(loc, lines)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (l Logs) stream(loc ports.LogLocation, lines int) (*logStream, error) {
	if lines < 1 {
		return nil, fmt.Errorf("tail lines must be at least 1, got %d", lines)
	}
	path, err := LogPath(loc)
	if err != nil {
		return nil, err
	}
	limit := l.MaxBytes
	if limit <= 0 {
		limit = DefaultTailLimit
	}
	return &logStream{path: path, lines: lines, limit: limit}, nil
}

type logStream struct {
	path  string
	lines int // Zero once the initial tail has been taken, even if absent.
	limit int
	last  *logSegment // Pinned until the next segment, even after unlink.
	buf   []byte
}

func (s *logStream) Close() error {
	if s.last == nil {
		return nil
	}
	f := s.last.file
	s.last = nil
	return f.Close()
}

func (s *logStream) tail(ctx context.Context) ([]byte, error) {
	lines := s.lines
	s.lines = 0
	w, err := openWindow(ctx, s.path, s.limit)
	if err != nil {
		return nil, err
	}
	defer w.close()
	data, err := w.tail(s.limit, lines)
	if err != nil {
		return nil, err
	}
	s.last, w.newest = w.newest, nil
	return data, nil
}

func (s *logStream) Drain(ctx context.Context, out io.Writer) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.lines > 0 {
		data, err := s.tail(ctx)
		if err != nil || len(data) == 0 {
			return 0, err
		}
		return writeLogBytes(out, data)
	}

	// The usual poll needs only one stat and reads no historical bytes.
	if s.last != nil {
		info, err := os.Lstat(s.path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, err
		}
		if err == nil && os.SameFile(info, s.last.info) {
			return s.appendTo(ctx, out, info)
		}
	}

	w, err := openWindow(ctx, s.path, 0)
	if err != nil {
		if s.last != nil && errors.Is(err, ports.ErrLogUnavailable) {
			return 0, fmt.Errorf("log %s disappeared while following", s.path)
		}
		return 0, err
	}
	defer w.close()
	var written int64
	// A new log born after an empty initial tail should start at byte
	// zero. If it has already rotated we cannot prove nothing was lost.
	gap := w.older != nil || w.newest.file.Name() != s.path
	if s.last != nil {
		if os.SameFile(s.last.info, w.newest.info) {
			// Between rename and creation the newest file is still ours.
			return s.appendTo(ctx, out, w.newest.info)
		}
		// The writer closes before renaming. Now that we have pinned
		// the successor, the old descriptor has its final size.
		final, err := s.last.file.Stat()
		if err != nil {
			return 0, err
		}
		written, err = s.appendTo(ctx, out, final)
		if err != nil {
			return written, err
		}
		gap = w.older == nil || !os.SameFile(s.last.info, w.older.info)
		s.Close()
	}

	// If .1 isn't the segment we just drained, read the surviving
	// suffix once. Byte content cannot distinguish identical segments.
	if gap && w.older != nil {
		n, err := s.copyRange(ctx, out, w.older.file, 0, w.older.info.Size())
		written += n
		if err != nil {
			return written, err
		}
	}
	s.last, w.newest = w.newest, nil
	n, err := s.copyRange(ctx, out, s.last.file, 0, s.last.info.Size())
	if err == nil && gap {
		err = ports.ErrLogGap
	}
	return written + n, err
}

func (s *logStream) appendTo(ctx context.Context, out io.Writer, info fs.FileInfo) (int64, error) {
	start := s.last.info.Size()
	if info.Size() < start {
		return 0, fmt.Errorf("log %s was truncated while following", s.path)
	}
	n, err := s.copyRange(ctx, out, s.last.file, start, info.Size())
	s.last.info = info
	return n, err
}

// Copy only to the sampled end. A busy producer cannot starve cancellation
// or the next check of job state.
func (s *logStream) copyRange(ctx context.Context, out io.Writer, f *os.File, start, end int64) (int64, error) {
	var written int64
	for pos := start; pos < end; {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if s.buf == nil {
			s.buf = make([]byte, 32<<10)
		}
		chunk := s.buf[:min(int64(len(s.buf)), end-pos)]
		if _, err := f.ReadAt(chunk, pos); err != nil {
			return written, fmt.Errorf("read job log: %w", err)
		}
		n, err := writeLogBytes(out, chunk)
		written += n
		if err != nil {
			return written, err
		}
		pos += n
	}
	return written, nil
}

func writeLogBytes(out io.Writer, data []byte) (int64, error) {
	n, err := out.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return int64(n), err
}
