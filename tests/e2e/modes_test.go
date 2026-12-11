package e2e

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestDedicatedBuilderLifecycle covers the XQ-17 acceptance path in the
// default mode: init, run from a task worktree subdirectory with a local
// commit and excluded edits, wait, status, logs, request-id replay, and the
// final Git state of every checkout.
func TestDedicatedBuilderLifecycle(t *testing.T) {
	f := newFixture(t)
	base := f.git(f.repo, "rev-parse", "HEAD")

	// Setup can be repeated from any worktree and reports the same registration.
	first := f.initQueue(f.task)
	if !strings.Contains(first.stdout, "Registered dedicated builder at ") {
		t.Fatalf("init output:\n%s", first)
	}
	id := filepath.Base(f.stateDir)
	if f.builder != filepath.Join(f.home, ".local", "share", "xcodequeue", "builders", id) ||
		f.stateDir != filepath.Join(f.home, ".local", "state", "xcodequeue", id) {
		t.Fatalf("unexpected builder %s or state %s for HOME %s", f.builder, f.stateDir, f.home)
	}
	if again := f.ok(f.repo, "init"); again.stdout != first.stdout {
		t.Fatalf("repeated init changed its report:\n%s\nthen\n%s", first, again)
	}
	if common := f.git(f.builder, "rev-parse", "--path-format=absolute", "--git-common-dir"); common != filepath.Join(f.repo, ".git") {
		t.Fatalf("builder git common dir %s", common)
	}
	builderBefore := f.checkoutState(f.builder)
	if builderBefore.Head != base || builderBefore.Branch != "" || builderBefore.Status != "" {
		t.Fatalf("new dedicated builder: %+v, want clean detached %s", builderBefore, base)
	}
	repoBefore := f.checkoutState(f.repo)

	// A local-only commit plus staged, unstaged and untracked edits.
	if remotes := f.git(f.task, "remote"); remotes != "" {
		t.Fatalf("fixture unexpectedly has remotes: %s", remotes)
	}
	commit := f.commit(f.task, "app/VERSION", "v1-committed\n", "local change")
	writeFile(t, filepath.Join(f.task, "app", "staged.txt"), "staged\n")
	f.git(f.task, "add", "app/staged.txt")
	writeFile(t, filepath.Join(f.task, "app", "VERSION"), "v1-unstaged\n")
	writeFile(t, filepath.Join(f.task, "app", "untracked.txt"), "untracked\n")
	taskBefore := f.checkoutState(f.task)
	taskDiff := f.git(f.task, "diff", "HEAD")

	evidence := f.path("lifecycle.json")
	argv := fixtureArgv(
		"note=two words",
		`note=$HOME;echo injected *`,
		`note='single' "double" \back`,
		"note=",
		"read=VERSION",
		"read=staged.txt",
		"read=untracked.txt",
		"read=Sources/main.txt",
		"say=hello-from-job",
		"record="+evidence,
	)
	options := []string{"--request-id", "lifecycle-1", "--wait-timeout", "1m", "--run-timeout", "1m"}
	jobID, submitted := f.submit(filepath.Join(f.task, "app"), options, argv)
	if !strings.Contains(submitted.stderr, "Selected commit "+commit) || !strings.Contains(submitted.stderr, "Uncommitted changes were excluded.") {
		t.Fatalf("xq run stderr lacks the commit or exclusion notice:\n%s", submitted)
	}

	job, wait := f.waitDone(jobID)
	if job.Outcome != "succeeded" || wait.code != 0 {
		t.Fatalf("job %+v\n%s", job, wait)
	}

	// The worker ran the exact argv, without a shell, from the equivalent
	// directory of the builder, on the committed content only.
	rec := f.record(evidence)
	if !slices.Equal(rec.Argv, argv) {
		t.Fatalf("child argv %q, want %q", rec.Argv, argv)
	}
	if rec.Cwd != filepath.Join(f.builder, "app") {
		t.Fatalf("child cwd %s, want %s", rec.Cwd, filepath.Join(f.builder, "app"))
	}
	wantReads := map[string]string{
		"VERSION":          "v1-committed\n",
		"staged.txt":       "<missing>",
		"untracked.txt":    "<missing>",
		"Sources/main.txt": "source\n",
	}
	for name, want := range wantReads {
		if got := rec.Reads[name]; got != want {
			t.Errorf("child read %s = %q, want %q", name, got, want)
		}
	}
	if id := f.storedJobID(jobID); rec.JobID != id {
		t.Errorf("child XQ_JOB_ID %q, want stored ID %q for %s", rec.JobID, id, jobID)
	}

	logs := f.ok(f.task, "logs", jobID, "--tail", "5")
	if !strings.Contains(logs.stdout, "hello-from-job") {
		t.Errorf("log tail lacks child output:\n%s", logs)
	}

	// Status JSON follows the contract.
	q := f.status()
	if q.Paused || q.Builder.Mode != "dedicated" || q.Builder.Path != f.builder || q.Builder.Health != "healthy" || q.Builder.BlockReason != nil {
		t.Errorf("queue status %+v", q)
	}
	if len(q.Jobs) != 1 || q.Jobs[0].ID != jobID {
		t.Fatalf("queue jobs %+v", q.Jobs)
	}
	j := q.Jobs[0]
	if j.Sequence != 1 || j.Commit != commit || j.Branch != "task" || j.SourcePath != f.task || !slices.Equal(j.Argv, argv) {
		t.Errorf("job identity %+v", j)
	}
	if j.ExitCode == nil || *j.ExitCode != 0 || j.RunSeconds == nil || j.LastOutputAt == nil || j.Diagnostic != nil {
		t.Errorf("job result %+v", j)
	}
	times := []*time.Time{&j.AdmittedAt, j.ClaimedAt, j.StartedAt, j.ExitedAt, j.FinishedAt}
	for i, ts := range times {
		if ts == nil || ts.Location() != time.UTC {
			t.Fatalf("timestamp %d missing or not UTC in %+v", i, j)
		}
		if i > 0 && ts.Before(*times[i-1]) {
			t.Errorf("timestamp %d precedes its predecessor in %+v", i, j)
		}
	}
	if text := f.ok(f.task, "status", jobID); !strings.Contains(text.stdout, "succeeded") || !strings.Contains(text.stdout, commit) {
		t.Errorf("plain job status:\n%s", text)
	}

	// Replaying the request returns the same job without running it again;
	// different input under the same request ID is refused.
	if err := os.Remove(evidence); err != nil {
		t.Fatal(err)
	}
	replayID, _ := f.submit(filepath.Join(f.task, "app"), options, argv)
	if replayID != jobID {
		t.Fatalf("replay returned %s, want %s", replayID, jobID)
	}
	conflict := f.refuse(filepath.Join(f.task, "app"), append(append([]string{"run"}, options...), "--", fixtureBinary, "note=different")...)
	if !strings.Contains(conflict.stderr, "--request-id") {
		t.Errorf("request conflict diagnostic:\n%s", conflict)
	}
	f.waitRefReleased(jobID)
	f.waitWorkerExit()
	if exists(evidence) {
		t.Error("replayed request ran the command again")
	}
	if q := f.status(); len(q.Jobs) != 1 {
		t.Errorf("replay or conflict added jobs: %+v", q.Jobs)
	}

	// Final Git state: builder restored, other checkouts untouched, no refs left.
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Errorf("builder after job %+v, want %+v", got, builderBefore)
	}
	if got := f.checkoutState(f.task); got != taskBefore || f.git(f.task, "diff", "HEAD") != taskDiff {
		t.Errorf("task worktree changed: %+v, want %+v", got, taskBefore)
	}
	if got := f.checkoutState(f.repo); got != repoBefore {
		t.Errorf("main worktree changed: %+v, want %+v", got, repoBefore)
	}
	if refs := f.queueRefs(); refs != "" {
		t.Errorf("queue refs remain: %s", refs)
	}
}

// TestMainWorktreeMode registers the main worktree, runs a local commit from
// a linked worktree there, and checks pause, ready_to_edit and restoration
// of the original branch.
func TestMainWorktreeMode(t *testing.T) {
	f := newFixture(t)
	base := f.git(f.repo, "rev-parse", "HEAD")
	r := f.initQueue(f.task, "--use-main-worktree")
	if !strings.Contains(r.stdout, "Registered main_worktree builder at "+f.repo) || f.builder != f.repo {
		t.Fatalf("init output:\n%s", r)
	}
	f.ok(f.repo, "init", "--use-main-worktree")
	if conflict := f.refuse(f.task, "init"); !strings.Contains(conflict.stderr, "main_worktree") {
		t.Errorf("changing the registration should name the existing mode:\n%s", conflict)
	}
	if q := f.status(); q.Builder.Mode != "main_worktree" || q.Builder.Path != f.repo {
		t.Fatalf("registration changed by refused init: %+v", q.Builder)
	}
	repoBefore := f.checkoutState(f.repo)
	if repoBefore.Branch != "refs/heads/main" || repoBefore.Head != base || repoBefore.Status != "" {
		t.Fatalf("main worktree before: %+v", repoBefore)
	}
	// Ignored and untracked user files in the builder that do not collide
	// with the job survive.
	writeFile(t, filepath.Join(f.repo, ".git", "info", "exclude"), "*.local\n")
	writeFile(t, filepath.Join(f.repo, "notes.local"), "user notes\n")

	commit := f.commit(f.task, "app/VERSION", "v1-main-mode\n", "local change")
	started, release := f.path("main-started"), f.releasePath("main")
	evidence := f.path("main.json")
	jobID, _ := f.submit(f.task, nil, fixtureArgv("read=app/VERSION", "record="+evidence, "touch="+started, "await="+release))
	f.awaitFile(started)

	// While the job runs, the main worktree is detached at the job commit.
	if got := f.checkoutState(f.repo); got.Head != commit || got.Branch != "" {
		t.Fatalf("builder during job %+v, want detached %s", got, commit)
	}
	q := f.status()
	if q.ActiveJobID != jobID || q.ReadyToEdit || q.job(jobID).Phase != "running" {
		t.Fatalf("status during job %+v", q)
	}
	if p := f.ok(f.task, "pause"); strings.TrimSpace(p.stdout) != "Queue paused." {
		t.Fatalf("pause output:\n%s", p)
	}
	if q := f.status(); !q.Paused || q.ReadyToEdit || q.job(jobID).Phase != "running" {
		t.Fatalf("pause without abort changed the active job or reported ready: %+v", q)
	}

	f.release(release)
	if job, w := f.waitDone(jobID); job.Outcome != "succeeded" {
		t.Fatalf("job %+v\n%s", job, w)
	}
	rec := f.record(evidence)
	if rec.Cwd != f.repo || rec.Reads["app/VERSION"] != "v1-main-mode\n" {
		t.Fatalf("job ran in %s and read %q", rec.Cwd, rec.Reads["app/VERSION"])
	}
	f.eventually("ready_to_edit while paused and idle", func() (bool, string) {
		q := f.status()
		return q.ReadyToEdit && q.ActiveJobID == "", f.ok(f.task, "status").stdout
	})
	if got := f.checkoutState(f.repo); got != repoBefore {
		t.Fatalf("main worktree after job %+v, want %+v", got, repoBefore)
	}
	if readFile(t, filepath.Join(f.repo, "notes.local")) != "user notes\n" {
		t.Fatal("ignored user file changed")
	}
	if r := f.ok(f.task, "resume"); strings.TrimSpace(r.stdout) != "Queue resumed." {
		t.Fatalf("resume output:\n%s", r)
	}
	if q := f.status(); q.Paused || q.ReadyToEdit {
		t.Fatalf("status after resume %+v", q)
	}
	f.waitRefReleased(jobID)
	f.waitWorkerExit()
}

// TestPinnedLocalCommit moves the task branch and prunes unreachable objects
// while the job waits. The queue ref keeps the submitted commit available.
func TestPinnedLocalCommit(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	f.ok(f.task, "pause")
	pinned := f.commit(f.task, "app/VERSION", "v-pinned\n", "pinned")
	evidence := f.path("pinned.json")
	jobID, _ := f.submit(f.task, nil, fixtureArgv("read=app/VERSION", "record="+evidence))
	if ref := f.jobRef(jobID); ref != pinned {
		t.Fatalf("job ref %q, want %s", ref, pinned)
	}

	f.git(f.task, "reset", "-q", "--hard", "HEAD~1")
	later := f.commit(f.task, "app/VERSION", "v-later\n", "later")
	f.git(f.repo, "reflog", "expire", "--expire=now", "--all")
	f.git(f.repo, "gc", "-q", "--prune=now")
	if _, err := f.gitErr(f.repo, "cat-file", "-e", pinned+"^{commit}"); err != nil {
		t.Fatalf("pinned commit was pruned: %v", err)
	}

	f.ok(f.task, "resume")
	job, w := f.waitDone(jobID)
	if job.Outcome != "succeeded" || job.Commit != pinned {
		t.Fatalf("job %+v\n%s", job, w)
	}
	if got := f.record(evidence).Reads["app/VERSION"]; got != "v-pinned\n" {
		t.Fatalf("job read %q, want the pinned content", got)
	}
	if head := f.git(f.task, "rev-parse", "HEAD"); head != later {
		t.Fatalf("task worktree moved to %s", head)
	}
	f.waitRefReleased(jobID)
	f.waitWorkerExit()
}
