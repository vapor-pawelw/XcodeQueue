package e2e

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotCheckoutIsolatesFilters(t *testing.T) {
	for _, filter := range []string{"unset", "unspecified", "added-after-admission", "added-after-staging"} {
		t.Run(filter, func(t *testing.T) {
			f := newFixture(t)
			f.initQueue(f.task)
			f.ok(f.task, "pause")
			file := filepath.Join(f.task, "app", "VERSION")
			writeFile(t, file, "captured\n")
			runMarker := f.path("filter-ran")
			configureFilter := func() {
				f.git(f.repo, "config", "filter."+filter+".smudge", fmt.Sprintf("echo ran >> '%s'; sed s/captured/transformed/", runMarker))
				f.git(f.repo, "config", "filter."+filter+".clean", fmt.Sprintf("echo ran >> '%s'; sed s/transformed/captured/", runMarker))
				f.git(f.repo, "config", "filter."+filter+".required", "true")
			}
			ambiguous := filter == "unset" || filter == "unspecified"
			if ambiguous {
				writeFile(t, filepath.Join(f.task, ".gitattributes"), "app/VERSION filter="+filter+"\n")
				f.git(f.task, "add", ".gitattributes")
				configureFilter()
			}
			evidence := f.path("snapshot.json")
			options := []string{"--snapshot", "--request-id", "snapshot-filter"}
			argv := fixtureArgv("read=app/VERSION", "record="+evidence)
			id, _ := f.submit(f.task, options, argv)
			if !ambiguous {
				checkpoint := "claimed"
				if filter == "added-after-staging" {
					checkpoint = "staged"
				}
				f.hold(checkpoint)
				f.ok(f.task, "resume")
				f.reached(checkpoint)
				configureFilter()
				writeFile(t, filepath.Join(f.repo, ".git", "info", "attributes"), "app/VERSION filter="+filter+"\n")
				f.unhold(checkpoint)
			} else {
				f.ok(f.task, "resume")
			}
			if job, wait := f.waitDone(id); job.Outcome != "succeeded" {
				t.Fatalf("snapshot job %+v\n%s", job, wait)
			}
			if got := f.record(evidence).Reads["app/VERSION"]; got != "captured\n" {
				t.Fatalf("snapshot build read %q", got)
			}
			f.waitRefReleased(id)
			f.waitWorkerExit()
			if exists(runMarker) {
				t.Fatal("snapshot staging or restoration executed a clean/smudge driver")
			}
		})
	}
}

func TestSnapshotChecksStagedBytesBeforeLaunch(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	f.hold("launch")
	writeFile(t, filepath.Join(f.task, "app", "VERSION"), "captured\n")
	evidence := f.path("job.json")
	id, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv("record="+evidence))
	f.reached("launch")
	builderFile := filepath.Join(f.builder, "app", "VERSION")
	writeFile(t, builderFile, "modified\n")
	f.unhold("launch")
	job, wait := f.waitDone(id)
	if job.Outcome != "failed" || job.Diagnostic == nil || job.Diagnostic.Code != "snapshot_verification_failed" ||
		job.StartedAt != nil || exists(evidence) {
		t.Fatalf("snapshot verification job %+v\n%s", job, wait)
	}
	if f.status().Builder.Health != "blocked" || readFile(t, builderFile) != "modified\n" || f.jobRef(id) != job.Commit {
		t.Fatal("unverified builder bytes and blocked-job pin must be preserved")
	}
}

func TestSnapshotRefusesSourceBuilderAndPreservesHEADMode(t *testing.T) {
	f := newFixture(t)
	f.commit(f.repo, ".gitignore", "app/private\n", "ignore private input")
	f.initQueue(f.repo, "--use-main-worktree")
	private := filepath.Join(f.repo, "app", "private")
	writeFile(t, private, "private fixture\n")
	before := f.checkoutState(f.repo)
	cwd := filepath.Join(f.repo, "app")
	refused := f.refuse(cwd, "run", "--snapshot", "--", "/bin/cat", "private")
	if refused.stdout != "" || !strings.Contains(refused.stderr, "separate from the registered builder") {
		t.Fatalf("same-builder refusal:\n%s", refused)
	}
	assertNoSnapshotAdmission(f)
	if f.checkoutState(f.repo) != before || readFile(t, private) != "private fixture\n" {
		t.Fatal("same-builder refusal changed the original checkout")
	}

	headID, _ := f.submit(cwd, nil, fixtureArgv("read=VERSION"))
	if headID != "job-1" {
		t.Fatalf("default HEAD received %s after snapshot refusal", headID)
	}
	if job, wait := f.waitDone(headID); job.Outcome != "succeeded" || job.Commit != before.Head {
		t.Fatalf("HEAD job %+v\n%s", job, wait)
	}

	evidence := f.path("linked-snapshot.json")
	writeFile(t, filepath.Join(f.task, "app", "VERSION"), "linked capture\n")
	linkedID, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv("read=app/VERSION", "record="+evidence))
	if job, wait := f.waitDone(linkedID); job.Outcome != "succeeded" {
		t.Fatalf("linked snapshot with main builder %+v\n%s", job, wait)
	}
	if f.record(evidence).Reads["app/VERSION"] != "linked capture\n" || f.checkoutState(f.repo) != before {
		t.Fatal("snapshot did not use linked source and restore the main builder")
	}
}

func TestSnapshotRechecksLateHEADBeforePinning(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	f.ok(f.task, "pause")
	alternate := f.git(f.task, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "concurrent commit")
	wrapper := filepath.Join(f.bin, "git")
	script := fmt.Sprintf("#!/bin/sh\nset -eu\nfor arg do\n  if [ \"$arg\" = --format=%%ct ]; then /usr/bin/git update-ref refs/heads/task %s; fi\ndone\nexec /usr/bin/git \"$@\"\n", alternate)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	refused := f.refuse(f.task, "run", "--snapshot", "--", "/usr/bin/true")
	if refused.stdout != "" || !strings.Contains(refused.stderr, "source changed during snapshot capture") ||
		f.git(f.task, "rev-parse", "HEAD") != alternate {
		t.Fatalf("late HEAD update was not refused:\n%s", refused)
	}
	assertNoSnapshotAdmission(f)
}

func assertNoSnapshotAdmission(f *fixture) {
	f.t.Helper()
	if q := f.status(); q.ActiveJobID != "" || len(q.Jobs) != 0 {
		f.t.Fatalf("unexpected queue state %+v", q)
	}
	if refs := f.git(f.repo, "for-each-ref", "--format=%(refname)", "refs/xcodequeue/jobs"); refs != "" {
		f.t.Fatalf("unexpected pins %q", refs)
	}
}

func TestQueuePinsSuppressReferenceHooks(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	f.ok(f.task, "pause")
	marker := f.path("reference-hook")
	hook := filepath.Join(f.repo, ".git", "hooks", "reference-transaction")
	if err := os.WriteFile(hook, []byte(fmt.Sprintf("#!/bin/sh\necho \"$1\" >> '%s'\n", marker)), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, options := range [][]string{nil, {"--snapshot"}} {
		id, _ := f.submit(f.task, options, fixtureArgv("say=queued"))
		f.ok(f.task, "cancel", id)
		f.waitRefReleased(id)
	}
	if exists(marker) {
		t.Fatal("queue pin or unpin ran the repository reference hook")
	}
	head := f.git(f.repo, "rev-parse", "HEAD")
	f.git(f.repo, "update-ref", "refs/heads/unowned", head)
	if !exists(marker) {
		t.Fatal("ordinary Git reference transactions no longer invoke the configured hook")
	}
}

func TestSnapshotUsesLocalLFSObjectsDespiteGitOverrides(t *testing.T) {
	f, payload, pointer := snapshotLFSFixture(t)
	objects := filepath.Join(f.root, "empty-objects")
	if err := os.Mkdir(objects, 0o700); err != nil {
		t.Fatal(err)
	}
	evidence := f.path("lfs-job.json")
	args := append([]string{"run", "--snapshot", "--"}, fixtureArgv("read=app/asset.bin", "read=app/unselected.bin", "record="+evidence)...)
	r := f.runEnv(f.task, []string{"GIT_OBJECT_DIRECTORY=" + objects}, args...)
	if r.code != 0 {
		t.Fatalf("snapshot with inherited object override:\n%s", r)
	}
	id := strings.TrimSpace(r.stdout)
	if job, wait := f.waitDone(id); job.Outcome != "succeeded" {
		t.Fatalf("LFS snapshot %+v\n%s", job, wait)
	}
	if reads := f.record(evidence).Reads; reads["app/asset.bin"] != payload || reads["app/unselected.bin"] != pointer {
		t.Fatalf("LFS snapshot read the wrong selected or unselected input: %q", reads)
	}
	f.waitRefReleased(id)
}

func snapshotLFSFixture(t *testing.T) (*fixture, string, string) {
	t.Helper()
	f := newFixture(t)
	payload := "verified LFS content\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", digest, len(payload))
	writeFile(t, filepath.Join(f.task, ".gitattributes"), "*.bin filter=lfs -text\n")
	file := filepath.Join(f.task, "app", "asset.bin")
	writeFile(t, file, pointer)
	writeFile(t, filepath.Join(f.task, "app", "unselected.bin"), pointer)
	f.git(f.task, "add", ".gitattributes", "app/asset.bin", "app/unselected.bin")
	f.git(f.task, "commit", "-qm", "LFS pointers")
	writeFile(t, file, payload)
	writeFile(t, filepath.Join(f.repo, ".git", "lfs", "objects", digest[:2], digest[2:4], digest), payload)
	f.initQueue(f.task)
	writeFile(t, filepath.Join(f.stateDir, "lfs-required-paths"), "app/asset.bin\n")
	return f, payload, pointer
}

func TestSnapshotRejectsEditDuringAssetPreflight(t *testing.T) {
	f, _, _ := snapshotLFSFixture(t)
	reached, release := f.path("asset-preflight-reached"), f.releasePath("asset-preflight")
	wrapper := filepath.Join(f.bin, "git")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "$#" -ge 5 ] && [ "$1" = '--git-dir=%s' ] &&
   [ "$3" = rev-parse ] && [ "$5" = --git-common-dir ]; then
    touch '%s'
    while [ ! -e '%s' ]; do sleep 0.02; done
fi
exec /usr/bin/git "$@"
`, filepath.Join(f.builder, ".git"), reached, release)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.task, "app", "VERSION"), "captured\n")
	evidence := f.path("unexpected-launch.json")
	id, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv("record="+evidence))
	f.awaitFile(reached)
	edited := filepath.Join(f.builder, "app", "VERSION")
	content := "edit while LFS preflight is running\n"
	writeFile(t, edited, content)
	f.release(release)
	assertSnapshotVerificationFailure(t, f, id, evidence, edited, content, "app/VERSION")
}

func TestSnapshotRejectsReappearedRemovedInput(t *testing.T) {
	f, _, _ := snapshotLFSFixture(t)
	name := filepath.Join("app", "Sources", "main.txt")
	if err := os.Remove(filepath.Join(f.task, name)); err != nil {
		t.Fatal(err)
	}
	f.hold("launch")
	evidence := f.path("unexpected-launch.json")
	id, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv("read="+name, "record="+evidence))
	f.reached("launch")
	restored := filepath.Join(f.builder, name)
	if exists(restored) {
		t.Fatal("snapshot checkout kept the deleted file")
	}
	content := "deleted file reappeared during preparation\n"
	writeFile(t, restored, content)
	f.unhold("launch")
	assertSnapshotVerificationFailure(t, f, id, evidence, restored, content, "removed snapshot input")
}

func TestSnapshotAcceptsCaseOnlyRenames(t *testing.T) {
	f := newFixture(t)
	f.git(f.task, "mv", "app/VERSION", "app/version-temp")
	f.git(f.task, "mv", "app/version-temp", "app/version")
	f.git(f.task, "mv", "app/Sources", "app/sources-temp")
	f.git(f.task, "mv", "app/sources-temp", "app/sources")
	f.initQueue(f.task)
	// Keep the old directory spelling on disk on case-insensitive volumes.
	sibling := filepath.Join(f.builder, "app", "Sources", "local.tmp")
	writeFile(t, sibling, "local output")
	evidence := f.path("renamed-job.json")
	id, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv(
		"read=app/version", "read=app/sources/main.txt", "record="+evidence))
	if result, _ := f.waitDone(id); result.Outcome != "succeeded" {
		t.Fatalf("case-only rename snapshot failed: %+v", result)
	}
	rec := f.record(evidence)
	if rec.Reads["app/version"] != "v0\n" || rec.Reads["app/sources/main.txt"] != "source\n" {
		t.Fatalf("case-only rename snapshot read unexpected files: %+v", rec.Reads)
	}
	if got, err := os.ReadFile(sibling); err != nil || string(got) != "local output" {
		t.Fatalf("untracked sibling changed: %q, %v", got, err)
	}
	if status := f.status(); status.Builder.Health != "healthy" {
		t.Fatalf("builder was not restored: %+v", status.Builder)
	}
}

func TestSnapshotAcceptsCapturedTypeReplacementsAndOtherGeneratedInputs(t *testing.T) {
	f := newFixture(t)
	file := filepath.Join(f.task, "file-to-dir")
	dir := filepath.Join(f.task, "dir-to-symlink")
	removedDir := filepath.Join(f.task, "removed-dir")
	writeFile(t, file, "former file\n")
	writeFile(t, filepath.Join(dir, "VERSION"), "former directory input\n")
	writeFile(t, filepath.Join(removedDir, "input"), "former child\n")
	f.git(f.task, "add", "--", "file-to-dir", "dir-to-symlink", "removed-dir")
	f.git(f.task, "commit", "-qm", "add inputs before replacing their types")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(removedDir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(file, "input"), "captured child\n")
	if err := os.Symlink("app", dir); err != nil {
		t.Fatal(err)
	}
	f.git(f.task, "add", "-A", "--", "file-to-dir", "dir-to-symlink", "removed-dir")
	f.initQueue(f.task)
	f.hold("launch")
	evidence := f.path("replacement-job.json")
	id, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv("read=file-to-dir/input",
		"read=dir-to-symlink/VERSION", "read=unrelated-generated", "read=removed-dir", "record="+evidence))
	f.reached("launch")
	writeFile(t, filepath.Join(f.builder, "unrelated-generated"), "other builder input\n")
	writeFile(t, filepath.Join(f.builder, "removed-dir"), "generated regular file\n")
	f.unhold("launch")
	if job, wait := f.waitDone(id); job.Outcome != "succeeded" {
		t.Fatalf("snapshot with intentional file type replacements %+v\n%s", job, wait)
	}
	rec := f.record(evidence)
	if rec.Reads["file-to-dir/input"] != "captured child\n" || rec.Reads["dir-to-symlink/VERSION"] != "v0\n" ||
		rec.Reads["unrelated-generated"] != "other builder input\n" || rec.Reads["removed-dir"] != "generated regular file\n" {
		t.Fatalf("unexpected replacement and generated input bytes: %+v", rec.Reads)
	}
	f.waitRefReleased(id)
}

func TestSnapshotChecksRequiredPayloadAndUnselectedPointerBeforeLaunch(t *testing.T) {
	for _, file := range []string{"asset.bin", "unselected.bin"} {
		t.Run(file, func(t *testing.T) {
			f, payload, pointer := snapshotLFSFixture(t)
			f.hold("launch")
			evidence := f.path("unexpected-launch.json")
			id, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv("record="+evidence))
			f.reached("launch")
			edited := filepath.Join(f.builder, "app", file)
			want, replacement := payload, strings.Repeat("x", len(payload))
			if file == "unselected.bin" {
				want, replacement = pointer, payload
			}
			if readFile(t, edited) != want {
				t.Fatal("launch checkpoint ran before the selected LFS materialization")
			}
			writeFile(t, edited, replacement)
			f.unhold("launch")
			assertSnapshotVerificationFailure(t, f, id, evidence, edited, replacement, "app/"+file)
		})
	}
}

func assertSnapshotVerificationFailure(t *testing.T, f *fixture, id, evidence, edited, content, rel string) {
	t.Helper()
	job, wait := f.waitDone(id)
	if job.Outcome != "failed" || job.Diagnostic == nil || job.Diagnostic.Code != "snapshot_verification_failed" ||
		!strings.Contains(job.Diagnostic.Message, rel) || job.StartedAt != nil || exists(evidence) {
		t.Fatalf("snapshot launched or did not report the late edit: %+v\n%s", job, wait)
	}
	if f.status().Builder.Health != "blocked" || readFile(t, edited) != content || f.jobRef(id) != job.Commit {
		t.Fatal("verification failure did not preserve the changed file and blocked-job pin")
	}
}
