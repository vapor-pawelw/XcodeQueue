package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotSubmission(t *testing.T) {
	f := newFixture(t)
	f.commit(f.task, ".gitignore", "app/private\n", "ignore private input")
	base := f.git(f.task, "rev-parse", "HEAD")
	f.initQueue(f.task)
	f.ok(f.task, "pause")
	version := filepath.Join(f.task, "app", "VERSION")
	writeFile(t, version, "staged edit\n")
	f.git(f.task, "add", "app/VERSION")
	writeFile(t, version, "captured edit\n")
	if err := os.Remove(filepath.Join(f.task, "app", "Sources", "main.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.task, "app", "extra file"), "included\n")
	writeFile(t, filepath.Join(f.task, "app", "other"), "excluded\n")
	writeFile(t, filepath.Join(f.task, "app", "private"), "ignored\n")
	before := f.checkoutState(f.task)
	index := f.git(f.task, "rev-parse", "--path-format=absolute", "--git-path", "index")
	indexBefore := readFile(t, index)

	cwd := filepath.Join(f.task, "app")
	reads := []string{"read=VERSION", "read=Sources/main.txt", "read=extra file", "read=other", "read=private"}
	snapshotEvidence := f.path("snapshot.json")
	snapshotArgv := fixtureArgv(append(reads, "record="+snapshotEvidence)...)
	options := []string{"--snapshot", "--include", "app/extra file", "--request-id", "snapshot-build"}
	refused := f.refuse(cwd, "run", "--snapshot", "--include", "app/private", "--", "/usr/bin/true")
	if refused.stdout != "" || !strings.Contains(refused.stderr, "nonignored untracked") {
		t.Fatalf("ignored inclusion: %s", refused)
	}
	refused = f.refuse(cwd, "run", "--include", "app/extra file", "--", "/usr/bin/true")
	if refused.code != 2 || !strings.Contains(refused.stderr, "--include requires --snapshot") {
		t.Fatalf("include without snapshot: %s", refused)
	}
	job, submit := f.submit(cwd, options, snapshotArgv)
	pinned := f.jobRef(job)
	if job != "job-1" || pinned == "" || pinned == base || f.git(f.task, "rev-parse", pinned+"^") != base ||
		!strings.Contains(submit.stderr, "Selected commit "+pinned) || !strings.Contains(submit.stderr, "Other untracked files were excluded") {
		t.Fatalf("unexpected admission for %s / %s:\n%s", job, pinned, submit)
	}
	if replay, _ := f.submit(cwd, options, snapshotArgv); replay != job {
		t.Fatalf("snapshot retry = %s, want %s", replay, job)
	}
	if got := readFile(t, index); got != indexBefore {
		t.Fatal("snapshot changed the submitting index")
	}
	if after := f.checkoutState(f.task); after != before || readFile(t, version) != "captured edit\n" {
		t.Fatalf("snapshot changed checkout: before %+v, after %+v", before, after)
	}

	writeFile(t, version, "later edit\n")
	conflict := f.refuse(cwd, append(append([]string{"run"}, options...), append([]string{"--"}, snapshotArgv...)...)...)
	if conflict.stdout != "" || !strings.Contains(conflict.stderr, "Use a different --request-id") {
		t.Fatalf("changed source replay: %s", conflict)
	}
	defaultEvidence := f.path("head.json")
	headJob, headSubmit := f.submit(cwd, nil, fixtureArgv(append(reads, "record="+defaultEvidence)...))
	if headJob != "job-2" || f.jobRef(headJob) != base || !strings.Contains(headSubmit.stderr, "Uncommitted changes were excluded") {
		t.Fatalf("HEAD submission: %s", headSubmit)
	}

	f.git(f.repo, "gc", "-q", "--prune=now")
	f.ok(f.task, "resume")
	if result, wait := f.waitDone(job); result.Outcome != "succeeded" || result.Commit != pinned ||
		result.SourcePath != f.task || result.Branch != "task" {
		t.Fatalf("snapshot job %+v\n%s", result, wait)
	}
	if result, wait := f.waitDone(headJob); result.Outcome != "succeeded" || result.Commit != base {
		t.Fatalf("HEAD job %+v\n%s", result, wait)
	}
	rec := f.record(snapshotEvidence)
	if rec.Cwd != filepath.Join(f.builder, "app") || rec.Reads["VERSION"] != "captured edit\n" ||
		rec.Reads["Sources/main.txt"] != "<missing>" || rec.Reads["extra file"] != "included\n" ||
		rec.Reads["other"] != "<missing>" || rec.Reads["private"] != "<missing>" {
		t.Fatalf("unexpected snapshot result %+v", rec)
	}
	headRec := f.record(defaultEvidence)
	if headRec.Reads["VERSION"] != "v0\n" || headRec.Reads["Sources/main.txt"] != "source\n" || headRec.Reads["extra file"] != "<missing>" {
		t.Fatalf("unexpected HEAD result %+v", headRec)
	}
	if readFile(t, version) != "later edit\n" || f.git(f.task, "rev-parse", "HEAD") != base {
		t.Fatal("worker changed the source worktree")
	}

	// A terminal replay works even after the job ref and its objects are gone.
	f.waitRefReleased(job)
	f.waitRefReleased(headJob)
	f.waitWorkerExit()
	f.git(f.repo, "gc", "-q", "--prune=now")
	writeFile(t, version, "captured edit\n")
	if replay, retry := f.submit(cwd, options, snapshotArgv); replay != job || !strings.Contains(retry.stderr, "Selected commit "+pinned) {
		t.Fatalf("terminal retry: %s", retry)
	}
	if len(f.status().Jobs) != 2 || f.jobRef(job) != "" {
		t.Fatal("terminal replay added a job or left a pin")
	}
}
