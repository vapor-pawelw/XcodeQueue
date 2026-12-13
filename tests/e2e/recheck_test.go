package e2e

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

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
