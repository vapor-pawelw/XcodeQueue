package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"xcodequeue/internal/ports"
)

func testLog(t *testing.T, loc ports.LogLocation, segment int64, initial string) *logWriter {
	t.Helper()
	w, err := createLog(loc, segment*2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.close(); err != nil {
			t.Error(err)
		}
	})
	io.WriteString(w, initial)
	return w
}

func testStream(t *testing.T, loc ports.LogLocation, limit, lines int) ports.LogStream {
	t.Helper()
	stream, err := (Logs{MaxBytes: limit}).Follow(loc, lines)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stream.Close(); err != nil {
			t.Error(err)
		}
	})
	return stream
}

func checkDrain(t *testing.T, stream ports.LogStream, want string, wantErr error) {
	t.Helper()
	var out bytes.Buffer
	n, err := stream.Drain(t.Context(), &out)
	if !errors.Is(err, wantErr) || n != int64(len(want)) || out.String() != want {
		t.Fatalf("drained %d bytes %q, %v, want %q, %v", n, out.String(), err, want, wantErr)
	}
}

type logOutput func([]byte) (int, error)

func (f logOutput) Write(p []byte) (int, error) { return f(p) }

func TestLogStreamFollowsFromBeforeCreation(t *testing.T) {
	loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "opaque"}
	stream := testStream(t, loc, 4, 1)
	checkDrain(t, stream, "", ports.ErrLogUnavailable)
	checkDrain(t, stream, "", ports.ErrLogUnavailable)

	// Everything after attachment is new, even when the first batch
	// exceeds both initial tail limits. Split UTF-8 across a rotation.
	w := testLog(t, loc, 8, "go\ngo\n")
	checkDrain(t, stream, "go\ngo\n", nil)
	for _, p := range []string{"\xf0", "\x9f", "\x9a\x80", "\r\n", "go\ngo\n", "go\ngo\n", "end\x00"} {
		io.WriteString(w, p)
		checkDrain(t, stream, p, nil)
		checkDrain(t, stream, "", nil)
	}
}

func TestLogStreamTailAndRotationDuringWrite(t *testing.T) {
	loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "opaque"}
	w := testLog(t, loc, 12, "skip\nsame\nsame\npart")
	// The initial tail spans both segments. Rotate while writing that
	// tail to prove the cursor came from the read, not a later stat.
	stream := testStream(t, loc, 9, 2)
	n, err := stream.Drain(t.Context(), logOutput(func(data []byte) (int, error) {
		if string(data) != "same\npart" {
			t.Fatalf("initial tail %q", data)
		}
		io.WriteString(w, "ial\nsame\n")
		return len(data), nil
	}))
	if n != 9 || err != nil {
		t.Fatalf("tail wrote %d bytes, %v", n, err)
	}
	checkDrain(t, stream, "ial\nsame\n", nil)
	for range 10 {
		io.WriteString(w, "same\nsame\n")
		checkDrain(t, stream, "same\nsame\n", nil)
	}
}

func TestLogStreamBetweenRenameAndCreate(t *testing.T) {
	loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "opaque"}
	w := testLog(t, loc, 16, "first\n")
	stream := testStream(t, loc, 0, 1)
	checkDrain(t, stream, "first\n", nil)
	io.WriteString(w, "last")
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(w.path, w.path+".1"); err != nil {
		t.Fatal(err)
	}
	checkDrain(t, stream, "last", nil)
	checkDrain(t, stream, "", nil)
	other := testStream(t, loc, 0, 1)
	checkDrain(t, other, "last", nil)
	testLog(t, loc, 16, " part\n")
	for _, reader := range []ports.LogStream{stream, other} {
		checkDrain(t, reader, " part\n", nil)
		checkDrain(t, reader, "", nil)
	}
}

func TestLogStreamOverrunDrainsPinnedAndRetainedBytesOnce(t *testing.T) {
	loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "opaque"}
	w := testLog(t, loc, 8, "start")
	stream := testStream(t, loc, 0, 1)
	checkDrain(t, stream, "start", nil)
	io.WriteString(w, "!1\nmissing\nrepeat!\nrepeat!\n")
	checkDrain(t, stream, "!1\nrepeat!\nrepeat!\n", ports.ErrLogGap)
	checkDrain(t, stream, "", nil)
	io.WriteString(w, "final")
	checkDrain(t, stream, "final", nil)
}

func TestLogStreamErrors(t *testing.T) {
	loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "opaque"}
	w := testLog(t, loc, 1<<20, "start")
	if _, err := (Logs{}).Follow(loc, 0); err == nil {
		t.Error("follow accepted zero lines")
	}
	stream := testStream(t, loc, 0, 1)
	if _, err := stream.Drain(t.Context(), logOutput(func([]byte) (int, error) {
		return 0, io.ErrClosedPipe
	})); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("disconnected writer: %v", err)
	}
	stream = testStream(t, loc, 0, 1)
	checkDrain(t, stream, "start", nil)
	io.WriteString(w, "x")
	if _, err := stream.Drain(t.Context(), logOutput(func([]byte) (int, error) {
		return 0, nil
	})); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write: %v", err)
	}
	stream = testStream(t, loc, 0, 1)
	checkDrain(t, stream, "startx", nil)
	io.WriteString(w, strings.Repeat("x", 256<<10))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n, err := stream.Drain(ctx, logOutput(func(p []byte) (int, error) {
		cancel()
		return len(p), nil
	}))
	if !errors.Is(err, context.Canceled) || n == 0 || n >= 256<<10 {
		t.Fatalf("cancel during drain wrote %d bytes, %v", n, err)
	}
	stream = testStream(t, loc, 4, 1)
	checkDrain(t, stream, "xxxx", nil)
	if err := os.Truncate(w.path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Drain(t.Context(), io.Discard); err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("truncation: %v", err)
	}
}

func TestLogTailBoundaries(t *testing.T) {
	for _, tt := range []struct {
		segment int64
		limit   int
		lines   int
		want    string
	}{
		{32, 6, 10, "bb\ncc\n"}, // First byte follows a newline.
		{6, 6, 10, "bb\ncc\n"},  // Newline in the older segment.
		{8, 6, 10, "bb\ncc\n"},  // Limit inside the older segment.
		{8, 5, 10, "cc\n"},      // Drop a cut line.
		{8, 2, 10, "c\n"},       // Keep the only available line.
		{8, 8, 1, "cc\n"},
	} {
		loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "opaque"}
		testLog(t, loc, tt.segment, "aaaaa\nbb\ncc\n")
		got, err := (Logs{MaxBytes: tt.limit}).Tail(t.Context(), loc, tt.lines)
		if string(got) != tt.want || err != nil {
			t.Errorf("%+v: tail %q, %v", tt, got, err)
		}
		checkDrain(t, testStream(t, loc, tt.limit, tt.lines), tt.want, nil)
	}
}

func TestLogTailRejectsUnsafeSegments(t *testing.T) {
	for _, kind := range []string{"symlink", "same file", "fifo", "directory"} {
		t.Run(kind, func(t *testing.T) {
			loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "opaque"}
			w := testLog(t, loc, 8, "safe")
			old := w.path + ".1"
			var err error
			switch kind {
			case "symlink":
				err = os.Symlink(w.path, old)
			case "same file":
				err = os.Link(w.path, old)
			case "fifo":
				err = syscall.Mkfifo(old, 0o600)
			case "directory":
				err = os.Mkdir(old, 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := (Logs{}).Tail(t.Context(), loc, 10); err == nil || len(got) > 0 {
				t.Fatalf("read unsafe segments: %q, %v", got, err)
			}
		})
	}
}

func TestLogTailConcurrentRotation(t *testing.T) {
	loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "opaque"}
	w := testLog(t, loc, 128, "0000000\n")
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 1; i < 4096; i++ {
			fmt.Fprintf(w, "%07d\n", i)
		}
	})
	defer wg.Wait()
	for range 512 {
		data, err := (Logs{}).Tail(t.Context(), loc, 100)
		if err != nil {
			t.Fatal(err)
		}
		last := -1
		for line := range strings.Lines(string(data)) {
			number, err := strconv.Atoi(strings.TrimSuffix(line, "\n"))
			if err != nil || last >= 0 && number != last+1 {
				t.Fatalf("discontinuous tail during rotation: %q", data)
			}
			last = number
		}
	}
}
