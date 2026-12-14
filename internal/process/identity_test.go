//go:build darwin

package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// crashStart runs Supervisor.Start in a separate worker process that is
// SIGKILLed right after the child is launched and before the launch record
// holds its identity, and returns the orphaned child's PID.
func crashStart(t *testing.T, spec ports.ProcessSpec) int {
	t.Helper()
	argv := fixtureArgv("crash-start", spec.Log.StateDir, spec.Log.JobID, spec.Directory)
	cmd := exec.Command(argv[0], append(argv[1:], spec.Argv...)...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("worker was not killed after launch: %v, output %q", err, out)
	}
	pid, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(string(out)), "pid "))
	if err != nil {
		t.Fatalf("worker output %q: %v", out, err)
	}
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL) })
	return pid
}

func waitOrphaned(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if p, err := readProc(pid); err == nil && p.PPID == 1 {
			// Let a wrapper finish exec before the process is inspected.
			time.Sleep(200 * time.Millisecond)
			return
		}
	}
	t.Fatalf("process %d was not orphaned", pid)
}

func inspectUntilStopped(t *testing.T, s *Supervisor, spec ports.ProcessSpec, identity *model.ProcessIdentity) {
	t.Helper()
	var activity model.ProcessActivity
	var err error
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if activity, err = s.Inspect(context.Background(), identity, spec); err == nil && activity == model.ActivityStopped {
			return
		}
	}
	t.Fatalf("inspect did not report stopped: %v %v", activity, err)
}

// TestWorkerKilledBeforeIdentityRecord is the recurrence test for a worker
// SIGKILLed after exec and before any identity was saved, with Apple platform
// binaries whose exec environment hides the job marker.
func TestWorkerKilledBeforeIdentityRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want model.ProcessActivity
	}{
		// The child holds the launch lock on descriptor 3, even after leaving
		// the job directory.
		{"lock_held", []string{"/bin/sh", "-c", "cd / && exec /bin/sleep 30"}, model.ActivityLive},
		// The child dropped the lock; OS evidence still ties it to the job.
		{"lock_closed", []string{"/bin/sh", "-c", "exec 3<&- && exec /bin/sleep 30"}, model.ActivityUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(fastOptions())
			spec := newSpec(t, tc.argv)
			pid := crashStart(t, spec)
			waitOrphaned(t, pid)
			st, err := readLaunchRecord(spec.Log)
			if err != nil || !st.present || st.identity != nil {
				t.Fatalf("launch record %+v %v", st, err)
			}
			activity, err := New(fastOptions()).Inspect(context.Background(), nil, spec)
			if activity != tc.want {
				t.Fatalf("inspect after worker crash: %v %v, want %v", activity, err, tc.want)
			}
			t.Logf("inspect after worker crash: %v %v", activity, err)
			syscall.Kill(-pid, syscall.SIGKILL)
			assertGone(t, pid)
			inspectUntilStopped(t, s, spec, nil)
		})
	}
}

func TestLaunchRecordHoldsIdentity(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, []string{"/bin/sleep", "30"})
	h := start(t, s, spec)
	identity := h.Identity()
	st, err := readLaunchRecord(spec.Log)
	if err != nil || st.identity == nil || *st.identity != identity || st.locked {
		t.Fatalf("launch record %+v %v, want identity %+v unlocked", st, err, identity)
	}
	// A runner that died before journaling the identity still finds it.
	if activity, err := New(fastOptions()).Inspect(context.Background(), nil, spec); err != nil || activity != model.ActivityLive {
		t.Fatalf("inspect running job without journaled identity: %v %v", activity, err)
	}
	h.RequestStop()
	if res := wait(t, h); res.Activity != model.ActivityStopped {
		t.Fatalf("unexpected result %+v", res)
	}
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		if activity, err := s.Inspect(context.Background(), id, spec); err != nil || activity != model.ActivityStopped {
			t.Fatalf("inspect after stop (identity %v): %v %v", id, activity, err)
		}
	}
}

func TestParseLaunchIdentity(t *testing.T) {
	if id := parseLaunchIdentity("12 12 1700000000.000001\n"); id == nil || id.PID != 12 || id.StartID != "1700000000.000001" {
		t.Fatalf("valid record parsed as %+v", id)
	}
	for _, torn := range []string{"", "12", "12 12 1700000000.000001", "12 12 1700000000.0000\n", "12 12 1700000000.000001\nx", "-1 1 1.000000\n"} {
		if id := parseLaunchIdentity(torn); id != nil {
			t.Fatalf("torn record %q parsed as %+v", torn, id)
		}
	}
}

func TestCancelHelperExitWatch(t *testing.T) {
	// The issuing process lives throughout the test. Cancellation must
	// interrupt a wait with no deadline without clearing the process.
	p, err := readProc(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- waitForHelperExits(ctx, []procInfo{p}) }()
	select {
	case err := <-done:
		t.Fatalf("watch completed with the original identity still live: %v", err)
	case <-time.After(25 * time.Millisecond):
		cancel()
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled exit wait returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not wake the exit watch")
	}
}

// TestEscapedAppleBinaryIsUnverified covers a platform binary that left the
// session: its redacted environment hides the job marker.
func TestEscapedAppleBinaryIsUnverified(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("apple-daemon"))
	h := start(t, s, spec)
	res := wait(t, h)
	daemon := pids(t, waitForLog(t, s, spec, `pid (\d+)`, 1))[0]
	t.Cleanup(func() { syscall.Kill(daemon, syscall.SIGKILL) })
	if res.ExitCode == nil || *res.ExitCode != 0 || res.Activity != model.ActivityUnverified ||
		res.Diagnostic == nil || res.Diagnostic.Code != DiagEscapedProcesses ||
		!strings.Contains(res.Diagnostic.Message, strconv.Itoa(daemon)) {
		t.Fatalf("unexpected result %+v", res)
	}
	identity := h.Identity()
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		if activity, err := s.Inspect(context.Background(), id, spec); activity != model.ActivityUnverified || err == nil {
			t.Fatalf("inspect with escaped platform binary (identity %v): %v %v", id, activity, err)
		}
	}
	syscall.Kill(daemon, syscall.SIGKILL)
	assertGone(t, daemon)
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		if activity, err := s.Inspect(context.Background(), id, spec); err != nil || activity != model.ActivityStopped {
			t.Fatalf("inspect after exit (identity %v): %v %v", id, activity, err)
		}
	}
}

// spawnChurn starts unrelated platform binaries that run during a job and
// returns their PIDs: one orphaned to launchd in its own session with "/" as
// working directory, like a launchd agent or XPC service, and one orphaned in
// the test's own, older session while inside the job directory.
func spawnChurn(t *testing.T, jobDir string) []int {
	t.Helper()
	var churn []int
	for _, tc := range []struct {
		dir     string
		session bool
	}{{"/", true}, {jobDir, false}} {
		cmd := exec.Command("/bin/sh", "-c", "/bin/sleep 30 >/dev/null 2>&1 & echo $!")
		cmd.Dir = tc.dir
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: tc.session}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
		waitOrphaned(t, pid)
		churn = append(churn, pid)
	}
	return churn
}

// TestUnrelatedPlatformProcessesDoNotBlock is the clean idle case: processes
// with redacted environments that started during the job but belong to
// unrelated trees leave the job verified as stopped.
func TestUnrelatedPlatformProcessesDoNotBlock(t *testing.T) {
	opts := fastOptions()
	opts.GracePeriod = 10 * time.Second // A slow race-instrumented exit is not the subject.
	s := New(opts)
	spec := newSpec(t, fixtureArgv("graceful"))
	h := start(t, s, spec)
	waitForLog(t, s, spec, `ready`, 1)
	spawnChurn(t, spec.Directory)
	h.RequestStop()
	res := wait(t, h)
	if res.ExitCode == nil || *res.ExitCode != 0 || res.Activity != model.ActivityStopped || res.Diagnostic != nil {
		t.Fatalf("unexpected result %+v diagnostic %+v", res, res.Diagnostic)
	}
	identity := h.Identity()
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		if activity, err := s.Inspect(context.Background(), id, spec); err != nil || activity != model.ActivityStopped {
			t.Fatalf("inspect with unrelated processes (identity %v): %v %v", id, activity, err)
		}
	}

	// A launch record without identity whose lock is free, as left by a
	// worker that died before launching, is not blocked by the same churn
	// or by whatever else the system started meanwhile.
	idle := newSpec(t, []string{"/bin/sleep", "30"})
	log, err := createLog(idle.Log, 0)
	if err != nil {
		t.Fatal(err)
	}
	log.close()
	rec, err := createLaunchRecord(idle.Log)
	if err != nil {
		t.Fatal(err)
	}
	rec.close()
	spawnChurn(t, idle.Directory)
	if activity, err := s.Inspect(context.Background(), nil, idle); err != nil || activity != model.ActivityStopped {
		t.Fatalf("inspect idle launch record: %v %v", activity, err)
	}
}
