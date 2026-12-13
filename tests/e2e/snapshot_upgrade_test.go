package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const releasedV1 = "5ea0939"

func releasedV1Binary(t *testing.T) string {
	t.Helper()
	return releasedBinary(t, releasedV1)
}

func releasedBinary(t *testing.T, revision string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, "git", "cat-file", "-e", revision+"^{commit}").Run(); err != nil {
		t.Skipf("legacy worker test requires Git history containing %s", revision)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", "../..", "archive", revision).Output()
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	extract := exec.CommandContext(ctx, "/usr/bin/tar", "-xf", "-")
	extract.Dir, extract.Stdin = src, bytes.NewReader(out)
	if out, err := extract.CombinedOutput(); err != nil {
		t.Fatalf("extract released source: %v\n%s", err, out)
	}
	binary := filepath.Join(t.TempDir(), "xq-"+revision)
	build := exec.CommandContext(ctx, goTool(), "build", "-o", binary, "./cmd/xq")
	build.Dir = src
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build released worker: %v\n%s", err, out)
	}
	return binary
}

func TestSnapshotFormatUpgradeWithReleasedWorkers(t *testing.T) {
	legacy := releasedV1Binary(t)
	old := func(f *fixture, args ...string) result {
		f.t.Helper()
		return f.runBinary(f.task, []string{"XQ_TEST_IDLE_TIMEOUT=20s"}, legacy, args...)
	}
	oldOK := func(f *fixture, args ...string) string {
		f.t.Helper()
		r := old(f, args...)
		if r.code != 0 {
			f.t.Fatalf("released xq: %s", r)
		}
		return strings.TrimSpace(r.stdout)
	}

	t.Run("v1 HEAD and idle owner", func(t *testing.T) {
		f := newFixture(t)
		f.initQueue(f.task)
		// New clients must still interoperate with released clients on
		// ordinary requests, including request-ID replay in both directions.
		f.ok(f.task, "pause")
		id, _ := f.submit(f.task, []string{"--request-id", "head-v1"}, fixtureArgv("say=head"))
		if replay := oldOK(f, "run", "--request-id", "head-v1", "--", fixtureBinary, "say=head"); replay != id {
			t.Fatalf("released client replay = %s, want %s", replay, id)
		}
		f.waitWorkerExit()
		oldOK(f, "resume")
		oldOK(f, "wait", id)
		f.waitRefReleased(id)
		assertStateVersion(t, f, 1)
		pid := f.workerPID()
		assertReleasedOwner(t, pid, legacy)

		writeFile(t, filepath.Join(f.task, "app", "VERSION"), "snapshot after v1\n")
		assertSnapshotUpgradeRefused(t, f, pid)
		oldOK(f, "status", "--json")
		f.ok(f.task, "pause")
		f.waitWorkerExit()

		// The first v3 admission starts its own compatible worker. A paused
		// deadline proves that the handoff does not need another activation.
		timeout, _ := f.submit(f.task, []string{"--snapshot", "--wait-timeout", "350ms"}, fixtureArgv("say=never"))
		assertStateVersion(t, f, 3)
		if job, wait := f.waitDone(timeout); job.Outcome != "timed_out" || job.Diagnostic == nil || job.Diagnostic.Code != "wait_timeout" {
			t.Fatalf("compatible worker did not expire the queued snapshot: %+v\n%s", job, wait)
		}
		f.waitRefReleased(timeout)
		f.waitWorkerExit()
		if r := old(f, "status", "--json"); r.code == 0 || !strings.Contains(r.stderr, "state version 3 is newer than supported version 1") {
			t.Fatalf("released client should refuse v3: %s", r)
		}
	})

	t.Run("active v1 job keeps cancellation and deadlines", func(t *testing.T) {
		f := newFixture(t)
		f.initQueue(f.task)
		evidence := f.path("legacy-active.json")
		signal := f.path("legacy-cancelled")
		release := f.releasePath("legacy-active")
		argv := fixtureArgv("onsignal="+signal, "record="+evidence, "await="+release)
		id := oldOK(f, append([]string{"run", "--"}, argv...)...)
		f.awaitFile(evidence)
		f.eventually("released job started", func() (bool, string) {
			job := f.job(id)
			return job.StartedAt != nil, job.state()
		})
		f.ok(f.task, "pause")
		pending := oldOK(f, "run", "--wait-timeout", "500ms", "--", fixtureBinary, "say=must not launch")
		pid := f.workerPID()
		assertReleasedOwner(t, pid, legacy)
		assertSnapshotUpgradeRefused(t, f, pid)
		assertStateVersion(t, f, 1)
		f.ok(f.task, "cancel", id)
		if job, wait := f.waitDone(id); job.Outcome != "cancelled" || !exists(signal) {
			t.Fatalf("released worker did not act on persisted cancellation: %+v\n%s", job, wait)
		}
		if job, wait := f.waitDone(pending); job.Outcome != "timed_out" || job.StartedAt != nil {
			t.Fatalf("released worker did not enforce the queued deadline: %+v\n%s", job, wait)
		}
		f.waitRefReleased(id)
		f.waitRefReleased(pending)
		f.waitWorkerExit()
		assertStateVersion(t, f, 1)
	})
}

func assertReleasedOwner(t *testing.T, pid int, binary string) {
	t.Helper()
	out, err := exec.Command("/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil || !strings.Contains(string(out), filepath.Base(binary)+" __worker ") {
		t.Fatalf("worker %d is not the released executable: %q, %v", pid, out, err)
	}
}

func assertStateVersion(t *testing.T, f *fixture, want int) {
	t.Helper()
	data := readFile(t, filepath.Join(f.stateDir, "state.json"))
	var state struct {
		Version int
	}
	if err := json.Unmarshal([]byte(data), &state); err != nil {
		t.Fatal(err)
	}
	if state.Version != want || (want == 1 && strings.Contains(data, `"source_mode"`)) {
		t.Fatalf("expected state v%d, got v%d\n%s", want, state.Version, data)
	}
}

func assertSnapshotUpgradeRefused(t *testing.T, f *fixture, pid int) {
	t.Helper()
	if pid == 0 {
		t.Fatal("expected a released worker holding the lock")
	}
	before := f.status()
	refused := f.refuse(f.task, "run", "--snapshot", "--", fixtureBinary, "say=must not launch")
	if refused.stdout != "" || !strings.Contains(refused.stderr, "worker still owns the queue") || f.workerPID() != pid {
		t.Fatalf("unsafe upgrade or worker handoff: %s", refused)
	}
	q := f.status()
	if len(q.Jobs) != len(before.Jobs) || q.ActiveJobID != before.ActiveJobID {
		t.Fatalf("refusal changed admission history or ownership: before %+v, after %+v", before, q)
	}
	for _, job := range before.Jobs {
		job := q.job(job.ID)
		if job == nil {
			t.Fatal("refusal removed an existing job")
		}
		if job.Outcome == "" && f.jobRef(job.ID) == "" {
			t.Fatalf("refusal released prior job pin %s", job.ID)
		}
	}
	refs := f.git(f.repo, "for-each-ref", "--format=%(refname)", "refs/xcodequeue/jobs")
	for _, job := range before.Jobs {
		refs = strings.Replace(refs, "refs/xcodequeue/jobs/"+f.storedJobID(job.ID), "", 1)
	}
	if strings.TrimSpace(refs) != "" {
		t.Fatalf("refused snapshot leaked a candidate pin: %s", refs)
	}
}
