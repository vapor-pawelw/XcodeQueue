package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
)

func TestSuccessfulClientHelperDrain(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	before := f.checkoutState(f.builder)
	f.commit(f.task, "app/VERSION", "only in task\n", "task")
	id, _ := f.submit(f.task, nil, fixtureArgv("drain="+f.path("helper")))
	job, result := f.waitDone(id)
	if job.Outcome != "succeeded" || job.Diagnostic != nil || job.RecheckToken != "" ||
		alive(pidFrom(t, f.path("helper.pid"))) || f.checkoutState(f.builder) != before {
		t.Fatalf("short-lived helper should exit before verified restoration: %s", result)
	}
	f.waitRefReleased(id)
}

func (f *fixture) holdAppleHelper(pipe string) *os.File {
	f.t.Helper()
	if err := syscall.Mkfifo(pipe, 0600); err != nil {
		f.t.Fatal(err)
	}
	writer, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { writer.Close() })
	return writer
}

// Neither the elapsed grace period nor the disappearance of just one child
// is sufficient. /bin/cat has a redacted environment on macOS.
func TestDetachedHelpersHoldCheckoutUntilBothExit(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	before := f.checkoutState(f.builder)
	rev := f.commit(f.task, "app/VERSION", "only in task\n", "task")
	first, pipe := f.releasePath("first"), f.path("input")
	writer := f.holdAppleHelper(pipe)
	parent := f.path("leader")
	id, _ := f.submit(f.task, nil, fixtureArgv("touch="+parent, "escape="+first, "await="+first+".pid",
		"apple-pipe="+pipe, "exit=65"))
	f.eventually("client exit", func() (bool, string) {
		return exists(pipe+".pid") && !alive(pidFrom(t, parent)), "client still running"
	})
	firstPID, lastPID := pidFrom(t, first+".pid"), pidFrom(t, pipe+".pid")
	f.ok(f.task, "pause")
	// Hold both well beyond the old fixed 250 ms delay.
	time.Sleep(500 * time.Millisecond)
	f.release(first)
	f.eventually("marked helper exit", func() (bool, string) { return !alive(firstPID), "still running" })
	if !alive(lastPID) || f.job(id).Outcome != "" || f.recheckStatus().ReadyToEdit ||
		f.checkoutState(f.builder).Head != rev || f.jobRef(id) != rev {
		t.Fatal("job finalized or checkout released with a live Apple helper")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	job, result := f.waitDone(id)
	if job.Outcome != "failed" || job.ExitCode == nil || *job.ExitCode != 65 ||
		job.Diagnostic != nil || alive(lastPID) || f.checkoutState(f.builder) != before ||
		!f.recheckStatus().ReadyToEdit {
		t.Fatalf("helper exit should release the checkout and preserve the exit code: %s", result)
	}
	f.waitRefReleased(id)
}

func TestRecheckFailedBuildFromReleasedWorker(t *testing.T) {
	old := releasedBinary(t, "44492de")
	f := newFixture(t)
	current := f.xq
	f.xq = old
	f.initQueue(f.repo)
	before := f.checkoutState(f.builder)
	commit := f.commit(f.task, "app/VERSION", "only in task\n", "task")
	first, last := f.releasePath("first"), f.releasePath("last")
	id, _ := f.submit(f.task, nil, fixtureArgv("escape="+first, "escape="+last,
		"await="+first+".pid", "await="+last+".pid", "exit=65"))
	job, _ := f.waitDone(id)
	if job.Outcome != "failed" || job.ExitCode == nil || *job.ExitCode != 65 ||
		job.Diagnostic == nil || job.Diagnostic.Code != "escaped_processes" || job.RecheckToken != "" {
		t.Fatalf("released helper did not reproduce the blocked build: %+v", job)
	}
	f.waitWorkerExit()
	f.xq = current
	if q := f.recheckStatus(); q.DispatchState != model.DispatchBlocked || q.Paused || q.ReadyToEdit {
		t.Fatalf("the old worker's process block must prevent dispatch: %+v", q)
	}
	f.ok(f.task, "pause")
	token := f.job(id).RecheckToken
	if token == "" || !strings.Contains(f.ok(f.task, "status", id).stdout, "--if-block "+token) {
		t.Fatal("updated helper cannot recheck the original process block")
	}
	check := []string{"recheck", id, "--if-block", token}
	// A process block can be inspected regardless of the outer executable.
	// A helper-only job has no daemon to probe or discharge via a hint.
	if got := f.ok(f.task, "doctor", "--bazel", id, "--json", "--probe-idle"); !strings.Contains(got.stdout, `"observation":"no_bazel_probe"`) ||
		!strings.Contains(got.stdout, `"idle_probe":"not_attempted"`) {
		t.Fatalf("unexpected helper diagnosis: %s", got)
	}
	f.refuse(f.task, append(check, "--bazel-output-base", f.home)...)
	next, _ := f.submit(f.task, nil, fixtureArgv("touch="+f.path("ran")))
	for _, path := range []string{first, last} {
		pid := pidFrom(t, path+".pid")
		f.refuse(f.repo, check...)
		if !alive(pid) || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit ||
			f.job(id).RecheckToken != token || f.recheckStatus().ReadyToEdit {
			t.Fatal("a live helper was signalled or its checkout released")
		}
		f.release(path)
		f.eventually("helper exit", func() (bool, string) { return !alive(pid), "still running" })
	}
	launch := filepath.Join(f.stateDir, "logs", f.storedJobID(id)+".launch")
	original := readFile(t, launch)
	if err := os.Remove(launch); err != nil {
		t.Fatal(err)
	}
	f.refuse(f.task, check...)
	writeFile(t, launch, "999 999 111.000000\n")
	f.refuse(f.task, check...)
	writeFile(t, launch, original)
	if r := f.refuse(f.task, "recheck", id, "--if-block", "stale"); !strings.Contains(r.stderr, "still blocks a builder") {
		t.Fatalf("a stale token should not hide a current block: %s", r)
	}
	f.ok(f.task, check...)
	f.waitRefReleased(id)
	done, result := f.waitDone(id)
	if done.Outcome != "failed" || done.ExitCode == nil || *done.ExitCode != 65 || result.code != 1 ||
		done.Diagnostic == nil || *done.Diagnostic != *job.Diagnostic || done.RecheckToken != "" ||
		f.checkoutState(f.builder) != before || !f.recheckStatus().ReadyToEdit ||
		f.job(next).Phase != "queued" || exists(f.path("ran")) {
		t.Fatalf("recheck changed the build result, checkout or pause: %s", result)
	}
	if q := f.recheckStatus(); q.DispatchState != model.DispatchPaused || !q.Paused || !q.ReadyToEdit {
		t.Fatalf("manual edit clearance should coincide with a pause: %+v", q)
	}
	f.ok(f.task, "resume")
	if successor, r := f.waitDone(next); successor.Outcome != "succeeded" {
		t.Fatalf("successor failed after recheck: %s", r)
	}
	// A second operator can have an obsolete request and see the original
	// failure in history even though dispatch is now enabled.
	if r := f.refuse(f.repo, check...); !strings.Contains(r.stderr, "has no current process block") ||
		!strings.Contains(r.stderr, "status --history-limit 0") || strings.Contains(r.stderr, token) {
		t.Fatalf("obsolete recheck should direct the caller to live queue state: %s", r)
	}
	for _, args := range [][]string{{"status", "--history-limit", "0", "--json"}, {"doctor", "--json"}} {
		r := f.ok(f.task, args...)
		var q model.QueueStatus
		if err := json.Unmarshal([]byte(r.stdout), &q); err != nil || q.DispatchState != model.DispatchEnabled ||
			q.ReadyToEdit || q.Paused || q.Builder.Health != model.BuilderHealthy || q.Builder.BlockReason != nil || len(q.Jobs) > 0 {
			t.Fatalf("expected enabled dispatch without manual edit clearance: %s", r)
		}
	}
	if r := f.ok(f.task, "status", id); !strings.Contains(r.stdout, "failed") ||
		!strings.Contains(r.stdout, "Recorded at completion") || !strings.Contains(r.stdout, "Job dispatch: enabled") {
		t.Fatalf("historical job status should distinguish current dispatch: %s", r)
	}
	fresh, _ := f.submit(f.task, nil, fixtureArgv("touch="+f.path("after-stale-request")))
	if got, r := f.waitDone(fresh); got.Outcome != "succeeded" || !exists(f.path("after-stale-request")) || f.job(id).Outcome != "failed" {
		t.Fatalf("new work should run while the old job stays failed: %s", r)
	}
}

func TestFailedClientHelperDrain(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	before := f.checkoutState(f.builder)
	f.commit(f.task, "app/VERSION", "only in task\n", "task")
	helper := f.path("short-lived")
	id, _ := f.submit(f.task, nil, fixtureArgv("drain="+helper, "await="+helper+".pid", "exit=65"))
	job, result := f.waitDone(id)
	if job.Outcome != "failed" || job.ExitCode == nil || *job.ExitCode != 65 || result.code != 1 ||
		job.Diagnostic != nil || job.RecheckToken != "" || alive(pidFrom(t, helper+".pid")) ||
		f.checkoutState(f.builder) != before || f.recheckStatus().Builder.Health != "healthy" {
		t.Fatalf("short-lived helper should allow restoration without changing the failure: %s", result)
	}
	f.waitRefReleased(id)
}

func TestRecheckGuardsLocalEditsAndDispatch(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	commit := f.commit(f.task, "app/VERSION", "only in task\n", "task")
	release := f.releasePath("child")
	id, _ := f.submit(f.task, nil, fixtureArgv("escape="+release))
	job, _ := f.waitDone(id)
	if job.RecheckToken == "" {
		t.Fatal("expected blocked process")
	}
	child := pidFrom(t, release+".pid")
	f.release(release)
	f.eventually("helper exit", func() (bool, string) { return !alive(child), "child still live" })
	order := f.path("order")
	next, _ := f.submit(f.task, nil, fixtureArgv("order="+order, "begin=successor"))
	edit := filepath.Join(f.builder, "app/VERSION")
	writeFile(t, edit, "keep my edits\n")
	recheck := []string{"recheck", "--if-block", job.RecheckToken, id}
	if r := f.refuse(f.task, recheck...); strings.Contains(r.stderr, "xq recover") || !strings.Contains(r.stderr, "xq status "+id) {
		t.Fatalf("refusal should preserve the edit and point to the affected job: %s", r)
	}
	if readFile(t, edit) != "keep my edits\n" || exists(order) || f.jobRef(id) != commit ||
		f.job(next).Phase != "queued" || f.job(id).RecheckToken != job.RecheckToken {
		t.Fatal("unsuccessful verification discarded edits, a block or a pin, or dispatched the next job")
	}
	writeFile(t, edit, "only in task\n")
	// Both calls target the same block. Only one can clear it under the
	// worker lock. A running queue must then dispatch its successor once.
	_, first := f.startPoolCommand(f.task, nil, recheck...)
	_, second := f.startPoolCommand(f.repo, nil, recheck...)
	a, b := first(), second()
	if (a.code == 0) == (b.code == 0) {
		t.Fatalf("expected one successful recheck: %s\n%s", a, b)
	}
	f.waitRefReleased(id)
	if done, r := f.waitDone(next); done.Outcome != "succeeded" || strings.Count(readFile(t, order), "begin successor ") != 1 {
		t.Fatalf("successor did not run exactly once: %s", r)
	}
}

func TestJobRecheck(t *testing.T) {
	for _, mode := range []string{"dedicated", "main", "pool"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			switch mode {
			case "dedicated":
				f.initQueue(f.repo)
			case "main":
				f.initQueue(f.repo, "--use-main-worktree")
			case "pool":
				f.initPool()
			}
			before := f.checkoutState(f.builder)
			commit := f.commit(f.task, "app/VERSION", "only in task\n", "task")
			release := f.releasePath("child")
			id, _ := f.submit(f.task, nil, fixtureArgv("escape="+release))
			job, waited := f.waitDone(id)
			f.awaitFile(release + ".pid")
			child := pidFrom(t, release+".pid")
			token := job.RecheckToken
			if job.Outcome != "succeeded" || job.Diagnostic == nil || job.Diagnostic.Code != "escaped_processes" ||
				token == "" || !strings.Contains(waited.stdout, "xq recheck "+id+" --if-block "+token) {
				t.Fatalf("no scoped retry after successful client exit: %+v\n%s", job, waited)
			}
			for _, report := range []result{
				f.refuse(f.repo, "doctor"),
				f.ok(f.task, "status", "--history-limit", "0"),
			} {
				if strings.Count(report.stdout, "xq status "+id) != 1 || strings.Contains(report.stdout, token) {
					t.Fatalf("expected one pointer to the affected job, without a token: %s", report)
				}
			}
			f.ok(f.task, "pause")
			next, _ := f.submit(f.task, nil, fixtureArgv("touch="+f.path("ran")))
			f.refuse(f.repo, "recheck", next, "--if-block", token)
			refused := f.refuse(f.repo, "recheck", id, "--if-block", token)
			if !strings.Contains(refused.stderr, "xq status "+id) || strings.Contains(refused.stderr, "xq recover") {
				t.Fatalf("refusal should point to this job without escalating to general recovery: %s", refused)
			}
			if !alive(child) || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit || f.recheckStatus().ReadyToEdit {
				t.Fatal("live activity was released, stopped or restored")
			}
			f.release(release)
			f.eventually("escaped child exit", func() (bool, string) { return !alive(child), "child still live" })
			f.refuse(f.repo, "recheck", id, "--if-block", "obsolete")
			if f.jobRef(id) != commit || f.job(id).RecheckToken != token {
				t.Fatal("a mismatched token changed the block")
			}
			f.ok(f.repo, "recheck", id, "--if-block", token)
			f.waitRefReleased(id)
			f.refuse(f.task, "recheck", id, "--if-block", token)
			if got := f.checkoutState(f.builder); got != before {
				t.Fatalf("checkout was not restored: %+v, want %+v", got, before)
			}
			if q := f.recheckStatus(); !q.Paused || !q.ReadyToEdit || f.job(id).RecheckToken != "" || f.job(next).Phase != "queued" || exists(f.path("ran")) {
				t.Fatalf("recheck changed pause or another job: %+v", q)
			}
			f.ok(f.task, "resume")
			f.waitDone(next)
			f.awaitFile(f.path("ran"))
		})
	}
}

func (f *fixture) recheckStatus() model.QueueStatus {
	f.t.Helper()
	var q model.QueueStatus
	r := f.ok(f.task, "status", "--json")
	if err := json.Unmarshal([]byte(r.stdout), &q); err != nil || (q.SchemaVersion != 1 && q.SchemaVersion != 2) {
		f.t.Fatalf("invalid status: %v\n%s", err, r)
	}
	return q
}
