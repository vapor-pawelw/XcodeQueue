package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestEmptyResumeLeavesEnvironmentToSubmitter(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)

	// The GUI can run xq by absolute path without the user's build tools.
	gui := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "XQ_TEST_IDLE_TIMEOUT=4s"}
	f.ok(f.task, "pause")
	for range 2 { // Clear pause, then repeat on the already running queue.
		if r := f.runEnv(f.task, gui, "resume"); r.code != 0 || r.stdout != "Queue resumed.\n" || f.status().Paused {
			t.Fatalf("resume on an empty queue: %s", r)
		}
		if held, err := lockHeld(f.stateDir); err != nil || held {
			t.Errorf("empty resume left a worker running: held=%v, err=%v", held, err)
		}
	}

	// Use a real developer directory so /usr/bin/git can still run. Check
	// the child's environment without printing either variable in job logs.
	ctx, cancel := context.WithTimeout(t.Context(), commandTimeout)
	defer cancel()
	selected, err := f.command(ctx, f.task, nil, "/usr/bin/xcode-select", "-p").Output()
	if err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
set -eu
test "$(command -v myteam-build)" = "$HOME/.local/bin/myteam-build"
test "$DEVELOPER_DIR" = "$(/usr/bin/env -u DEVELOPER_DIR /usr/bin/xcode-select -p)"
`
	if err := os.WriteFile(filepath.Join(f.bin, "myteam-build"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	developerDir := strings.TrimSpace(string(selected))
	terminal := []string{"DEVELOPER_DIR=" + developerDir}
	run := f.runEnv(f.task, terminal, "run", "--", "myteam-build")
	if run.code != 0 {
		t.Fatal(run)
	}
	id := strings.TrimSpace(run.stdout)
	if job, wait := f.waitDone(id); job.Outcome != "succeeded" {
		t.Fatalf("submitter's build tool failed: %+v\n%s", job, wait)
	}
	state := readFile(t, filepath.Join(f.stateDir, "state.json"))
	if strings.Contains(state, developerDir) || strings.Contains(state, f.bin) {
		t.Fatal("queue state recorded the submitter's toolchain paths")
	}
	f.waitRefReleased(id)
}

func TestResumeRecoversOrphanWithoutQueuedJobs(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	before := f.checkoutState(f.builder)
	f.commit(f.task, "app/VERSION", "interrupted\n", "stage a different commit")
	f.hold("staged")
	ran := f.path("ran")
	id, _ := f.submit(f.task, nil, fixtureArgv("touch="+ran))
	if reached := f.reached("staged"); reached != f.storedJobID(id) {
		t.Fatalf("unexpected staged job %s", reached)
	}
	pid := f.workerPID()
	if pid <= 0 || !alive(pid) {
		t.Fatalf("missing fixture worker %d", pid)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	f.waitWorkerExit()
	f.unhold("staged")
	if q := f.status(); q.ActiveJobID != id || len(q.Jobs) != 1 {
		t.Fatalf("expected a lone orphaned lease: %+v", q)
	}

	f.ok(f.task, "resume")
	job, wait := f.waitDone(id)
	if job.Outcome != "failed" || job.Diagnostic == nil || job.Diagnostic.Code != "worker_interrupted" || exists(ran) {
		t.Fatalf("orphaned job after resume: %+v\n%s", job, wait)
	}
	f.waitRefReleased(id)
	if q := f.status(); q.ActiveJobID != "" || q.Builder.Health != "healthy" || f.checkoutState(f.builder) != before {
		t.Fatalf("builder was not restored by resume: %+v", q)
	}
}
