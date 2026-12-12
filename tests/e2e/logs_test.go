package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type logReader struct {
	cmd    *exec.Cmd
	stderr bytes.Buffer
	done   chan struct{}
	err    error
}

func (f *fixture) startLogReader(stdout *os.File, args ...string) *logReader {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), commandTimeout)
	defer stdout.Close() // The child has its own descriptor after Start.
	r := &logReader{done: make(chan struct{})}
	cmd, err := f.startXQ(ctx, f.repo, stdout, &r.stderr, append([]string{"logs"}, args...)...)
	if err != nil {
		cancel()
		f.t.Fatal(err)
	}
	r.cmd = cmd
	go func() {
		r.err = cmd.Wait()
		close(r.done)
	}()
	f.t.Cleanup(func() {
		cancel()
		<-r.done
	})
	return r
}

func (f *fixture) followToFile(name string, args ...string) *logReader {
	f.t.Helper()
	file, err := os.Create(f.path(name))
	if err != nil {
		f.t.Fatal(err)
	}
	return f.startLogReader(file, args...)
}

func (r *logReader) running(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
		t.Fatalf("reader returned early: %v, stderr %q", r.err, r.stderr.String())
	default:
	}
}

func (r *logReader) wait(t *testing.T, success bool) {
	t.Helper()
	select {
	case <-r.done:
		if (r.err == nil) != success || success && r.stderr.Len() != 0 {
			t.Fatalf("reader %q: %v, stderr %q", r.cmd.Args, r.err, r.stderr.String())
		}
	case <-time.After(stepTimeout):
		t.Fatalf("reader %q did not exit", r.cmd.Args)
	}
}

func (f *fixture) awaitLog(name, want string) {
	f.t.Helper()
	f.eventually("log output in "+name, func() (bool, string) {
		got := readFile(f.t, f.path(name))
		return got == want, fmt.Sprintf("got %q, want %q", got, want)
	})
}

func TestLogFollowFromQueueThroughRestore(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	f.ok(f.repo, "pause")
	f.hold("staged")
	f.hold("restore")
	release := f.releasePath("output")
	const first = "same\nsame\n🚀\npar"
	const last = "tial\nsame\nend"
	job, _ := f.submit(f.task, nil, []string{"/bin/sh", "-c", `
		printf '%s' "$1"
		while [ ! -f "$2" ]; do /bin/sleep 0.05; done
		printf '%s' "$3" >&2
		exit 7
	`, "log-fixture", first, release, last})
	f.refuse(f.repo, "logs", job)
	fromQueue := f.followToFile("all", job, "--follow", "--tail", "1")
	time.Sleep(settle)
	fromQueue.running(t)
	f.ok(f.task, "resume")
	f.reached("staged")
	fromQueue.running(t)
	f.unhold("staged")
	f.awaitLog("all", first)
	fromRunning := f.followToFile("some", "-f", f.storedJobID(job), "--tail=2")
	f.awaitLog("some", "🚀\npar")
	f.release(release)
	f.reached("restore")
	f.awaitLog("all", first+last)
	f.awaitLog("some", "🚀\npar"+last)
	fromQueue.running(t)
	fromRunning.running(t)
	f.unhold("restore")
	fromQueue.wait(t, true)
	fromRunning.wait(t, true)
	if status, _ := f.waitDone(job); status.Outcome != "failed" || status.ExitCode == nil || *status.ExitCode != 7 {
		t.Fatalf("job %+v", status)
	}
	if got := readFile(t, f.path("all")); got != first+last {
		t.Fatalf("final stream %q", got)
	}
	if got := readFile(t, f.path("some")); got != "🚀\npar"+last {
		t.Fatalf("final tail stream %q", got)
	}
	plain := f.ok(f.task, "logs", job, "--tail", "2")
	follow := f.ok(f.repo, "logs", "--follow", job, "--tail", "2")
	if plain.stdout != "same\nend" || follow.stdout != plain.stdout || follow.stderr != "" {
		t.Fatalf("terminal job tails:\n%s\n%s", plain, follow)
	}
}

func TestLogFollowCancellationAndSilence(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	f.ok(f.task, "pause")
	queued, _ := f.submit(f.task, nil, fixtureArgv("say=unexpected"))
	reader := f.followToFile("queued", queued, "-f")
	time.Sleep(settle)
	reader.running(t)
	f.ok(f.repo, "cancel", queued)
	reader.wait(t, true)
	if got := readFile(t, f.path("queued")); got != "" {
		t.Fatalf("prelaunch cancellation printed %q", got)
	}
	f.ok(f.task, "resume")
	silent, _ := f.submit(f.task, nil, fixtureArgv("note=silent"))
	if got := f.ok(f.repo, "logs", silent, "-f"); got.stdout != "" || got.stderr != "" {
		t.Fatalf("silent job: %s", got)
	}
	active, _ := f.submit(f.task, nil, fixtureArgv("onsignal="+f.path("stopped"), "say=running", "await="+f.releasePath("active")))
	reader = f.followToFile("active", "--follow", active)
	f.awaitLog("active", "running\n")
	f.ok(f.repo, "cancel", active)
	reader.wait(t, true)
	if job, _ := f.waitDone(active); job.Outcome != "cancelled" {
		t.Fatalf("cancelled job %+v", job)
	}
	if got, want := readFile(t, f.path("active")), f.ok(f.repo, "logs", active).stdout; got != want || !strings.Contains(got, "[xq] stopping") {
		t.Fatalf("cancellation output %q, stored %q", got, want)
	}
}

func TestLogFollowInterruptAndBrokenPipe(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	release := f.releasePath("reader")
	job, _ := f.submit(f.task, nil, fixtureArgv("say=running", "await="+release, "say=done"))
	reader := f.followToFile("until-interrupt", "-f", job)
	f.awaitLog("until-interrupt", "running\n")
	if err := reader.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	reader.wait(t, false)
	input, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	input.Close()
	f.startLogReader(output, job, "--follow").wait(t, false)
	if got := f.job(job); got.Phase != "running" || got.Outcome != "" {
		t.Fatalf("reader disconnect changed the job: %+v", got)
	}
	f.release(release)
	if got, _ := f.waitDone(job); got.Outcome != "succeeded" {
		t.Fatalf("job affected by reader disconnect: %+v", got)
	}
	if got := f.ok(f.task, "logs", job).stdout; got != "running\ndone\n" {
		t.Fatalf("stored log %q", got)
	}
}

// Cross the real 8 MiB boundary in one burst. Keep a second reader blocked
// on stdout throughout to verify that the worker can still finalize.
func TestLogFollowRotationAndSlowPipe(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	release := f.releasePath("burst")
	job, _ := f.submit(f.task, nil, []string{"/bin/sh", "-c", `
		printf 'before\n'
		while [ ! -f "$1" ]; do /bin/sleep 0.05; done
		/bin/dd if=/dev/zero bs=1048576 count=9 2>/dev/null || exit 1
		printf 'after'
	`, "rotation-fixture", release})
	reader := f.followToFile("burst", job, "-f")
	f.awaitLog("burst", "before\n")
	input, output, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	slow := f.startLogReader(output, job, "-f")
	if err := input.SetReadDeadline(time.Now().Add(stepTimeout)); err != nil {
		t.Fatal(err)
	}
	var prefix [7]byte
	if n, err := io.ReadFull(input, prefix[:]); err != nil || string(prefix[:]) != "before\n" {
		t.Fatalf("slow reader prefix %q, %v", prefix[:n], err)
	}
	f.release(release)
	var first [1]byte
	if _, err := io.ReadFull(input, first[:]); err != nil || first[0] != 0 {
		t.Fatalf("slow reader did not begin streaming the burst: %v", err)
	}
	if got, _ := f.waitDone(job); got.Outcome != "succeeded" {
		t.Fatalf("job stalled or failed: %+v", got)
	}
	slow.running(t)
	// Keep the full pipe open. SIGINT must stop the reader even if
	// stdout never becomes writable again.
	if err := slow.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	slow.wait(t, false)
	reader.wait(t, true)
	data, err := os.ReadFile(f.path("burst"))
	if err != nil || len(data) != 7+(9<<20)+5 || !bytes.HasPrefix(data, []byte("before\n")) ||
		!bytes.HasSuffix(data, []byte("after")) || bytes.Count(data, []byte{0}) != 9<<20 {
		t.Fatalf("stream across rotation: %d bytes, %v", len(data), err)
	}
}
