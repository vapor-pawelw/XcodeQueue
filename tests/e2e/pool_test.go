package e2e

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
)

func (f *fixture) poolStatus() model.QueueStatus {
	f.t.Helper()
	out := f.ok(f.task, "status", "--json")
	var status model.QueueStatus
	if err := json.Unmarshal([]byte(out.stdout), &status); err != nil {
		f.t.Fatalf("decode pool status: %v\n%s", err, out)
	}
	if status.SchemaVersion != 2 || status.Builder.Mode != model.BuilderPool || len(status.Builders) != 2 {
		f.t.Fatalf("invalid pool status: %s", out)
	}
	return status
}

func (f *fixture) initPool(options ...string) {
	f.t.Helper()
	out := f.ok(f.repo, append([]string{"init", "--builder-pool"}, options...)...)
	for _, line := range strings.Split(out.stdout, "\n") {
		if path, ok := strings.CutPrefix(line, "Queue state at "); ok {
			f.stateDir = path
		}
	}
	f.builder = f.poolStatus().Builders[0].Path
}

func TestBuilderPoolConcurrencyAndControls(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	f.ok(f.task, "pause")
	waitA, waitB := f.releasePath("a"), f.releasePath("b")
	waitExclusive := f.releasePath("exclusive")
	recA, recB := f.path("a.json"), f.path("b.json")
	a, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("onsignal="+f.path("cancel-a"), "slot-output=A", "record="+recA, "await="+waitA))
	b, _ := f.submit(f.repo, []string{"--isolated"}, fixtureArgv("slot-output=B", "record="+recB, "await="+waitB))
	exclusive, _ := f.submit(f.repo, nil, fixtureArgv("touch="+f.path("exclusive"), "await="+waitExclusive))
	last, _ := f.submit(f.repo, []string{"--isolated"}, fixtureArgv("touch="+f.path("last")))
	f.ok(f.repo, "resume")

	f.awaitFile(recA)
	f.awaitFile(recB) // Neither process can finish yet.
	snap := f.poolStatus()
	if !snap.GuardedCancel || !slices.Equal(snap.ActiveJobIDs, []string{a, b}) || snap.ActiveJobID != "" || snap.ReadyToEdit {
		t.Fatalf("status while commands overlap: %+v", snap)
	}
	// A stale waiting row for slot 2 cannot interrupt either running job.
	if out := f.refuse(f.task, "cancel", b, "--if-queued"); !strings.Contains(out.stderr, "no longer queued") ||
		f.jobRef(b) == "" || !slices.Equal(f.poolStatus().ActiveJobIDs, []string{a, b}) {
		t.Fatalf("guarded cancel during overlap: %s", out)
	}
	for i, expected := range []struct{ file, value string }{{recA, "A"}, {recB, "B"}} {
		var record struct {
			Slot      string `json:"slot"`
			Cwd       string `json:"cwd"`
			OutputDir string `json:"output_dir"`
		}
		if err := json.Unmarshal([]byte(readFile(t, expected.file)), &record); err != nil {
			t.Fatal(err)
		}
		slot := snap.Builders[i]
		if record.Slot != slot.ID || record.OutputDir != slot.OutputDir || record.Cwd != slot.Path ||
			readFile(t, filepath.Join(record.OutputDir, "artifact")) != expected.value {
			t.Fatalf("job landed in unexpected slot: %+v, slot %+v", record, slot)
		}
	}
	f.refuse(f.repo, "pause", "--abort")
	if f.poolStatus().Paused {
		t.Fatal("ambiguous abort changed pause")
	}
	f.ok(f.repo, "pause", "--abort", "--if-active", a)
	f.awaitFile(f.path("cancel-a"))
	if job, _ := f.waitDone(a); job.Outcome != "cancelled" {
		t.Fatalf("guarded abort ended as %+v", job)
	}
	if yes := f.poolStatus(); !yes.Paused || !slices.Equal(yes.ActiveJobIDs, []string{b}) || yes.ReadyToEdit {
		t.Fatalf("other slot lost or ready during pause: %+v", yes)
	}
	f.refuse(f.repo, "clean", "--apply", "--json")
	f.release(waitB)
	if job, _ := f.waitDone(b); job.Outcome != "succeeded" {
		t.Fatalf("guarded cancellation interrupted the second slot: %+v", job)
	}
	timingLog := readFile(t, filepath.Join(f.stateDir, "worker.log"))
	for _, job := range []string{a, b} {
		marker := regexp.MustCompile(fmt.Sprintf(
			`xq_phase_timing_v1 job=%s admitted_at=\S+ checkout_ns=[1-9][0-9]* assets_ns=[1-9][0-9]* restore_ns=[1-9][0-9]*`,
			regexp.QuoteMeta(job)))
		if !marker.MatchString(timingLog) {
			t.Fatalf("completed pool job %s has missing phase timing:\n%s", job, timingLog)
		}
	}
	if snap := f.poolStatus(); !snap.ReadyToEdit || len(snap.ActiveJobIDs) != 0 {
		t.Fatalf("paused idle pool: %+v", snap)
	}
	if f.job(exclusive).Phase != "queued" || f.job(last).Phase != "queued" {
		t.Fatal("pause did not preserve successors")
	}

	f.refuse(f.repo, "pause", "--abort", "--if-active", a)
	f.ok(f.repo, "resume")
	f.awaitFile(f.path("exclusive"))
	if f.job(last).Phase != "queued" {
		t.Fatal("isolated job bypassed the running exclusive job")
	}
	f.release(waitExclusive)
	exclusiveDone, _ := f.waitDone(exclusive)
	lastDone, _ := f.waitDone(last)
	if lastDone.StartedAt.Before(*exclusiveDone.FinishedAt) {
		t.Fatalf("exclusive job overlapped: %+v / %+v", exclusiveDone, lastDone)
	}

	f.ok(f.repo, "pause")
	second := snap.Builders[1].Path
	moved := filepath.Join(f.root, "moved-slot-2")
	f.git(f.repo, "worktree", "move", second, moved)
	if refusal := f.refuse(f.repo, "clean", "--apply", "--json"); !strings.Contains(refusal.stderr, "slot-2") {
		t.Fatalf("cleanup did not identify the unverified second slot: %s", refusal)
	}
	f.git(f.repo, "worktree", "move", moved, second)
	writeFile(t, filepath.Join(f.stateDir, "cleanup-outputs.json"),
		`{"schema_version":1,"outputs":[{"name":"slot-1","kind":"output_directory"},{"name":"slot-2","kind":"output_directory"}]}`)
	f.ok(f.repo, "clean", "--apply", "--json")
	for _, slot := range snap.Builders {
		if exists(slot.OutputDir) || !exists(filepath.Join(slot.Path, ".git")) {
			t.Fatalf("cleanup touched the checkout or retained outputs: %+v", slot)
		}
	}
}

func TestBuilderPoolUpgradeAndIndependentFailure(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	history, _ := f.submit(f.task, []string{"--request-id", "before-upgrade"}, fixtureArgv("say=durable history"))
	f.waitDone(history)
	f.ok(f.task, "pause")
	pending, _ := f.submit(f.task, nil, fixtureArgv("say=pending before upgrade"))
	f.ok(f.task, "init", "--builder-pool")
	f.ok(f.task, "init", "--builder-pool") // Setup is idempotent.
	before := f.poolStatus()
	if !before.Paused || before.Builders[0].Path != f.builder || f.job(pending).Phase != "queued" {
		t.Fatalf("upgrade changed paused queue: %+v", before)
	}
	replay, _ := f.submit(f.task, []string{"--request-id", "before-upgrade"}, fixtureArgv("say=durable history"))
	if history != replay || !strings.Contains(f.ok(f.repo, "logs", history).stdout, "durable history") {
		t.Fatal("upgrade lost history, logs or request identity")
	}
	f.ok(f.repo, "resume")
	f.waitDone(pending)

	f.ok(f.repo, "pause")
	dirty, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("edit=README.md"))
	f.ok(f.repo, "resume")
	f.waitDone(dirty)
	degraded := f.poolStatus()
	if degraded.Builder.Health != model.BuilderDegraded || degraded.DispatchHeld ||
		degraded.Builders[0].BlockReason == nil || degraded.Builders[1].Health != model.BuilderHealthy {
		t.Fatalf("expected isolated slot-1 checkout failure: %+v", degraded)
	}
	next, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("slot-output=healthy"))
	f.waitDone(next)
	if output := readFile(t, filepath.Join(degraded.Builders[1].OutputDir, "artifact")); output != "healthy" {
		t.Fatalf("healthy slot output %q", output)
	}
	f.ok(f.repo, "pause")
	f.refuse(f.repo, "recover") // A dirty checkout must not be overwritten.
	if f.poolStatus().ReadyToEdit {
		t.Fatal("degraded pool reported edit readiness")
	}
	if text := readFile(t, filepath.Join(f.builder, "README.md")); text != "fixture change\n" {
		t.Fatalf("recovery lost tracked changes: %q", text)
	}
	f.git(f.builder, "restore", "--", "README.md")
	f.ok(f.repo, "recover")
	if status := f.poolStatus(); !status.ReadyToEdit || status.Builder.Health != model.BuilderHealthy {
		t.Fatalf("pool after successful recovery: %+v", status)
	}

	moved := filepath.Join(f.root, "moved-builder")
	f.git(f.repo, "worktree", "move", f.builder, moved)
	if status := f.poolStatus(); status.ReadyToEdit || status.Builder.Health != model.BuilderDegraded {
		t.Fatalf("missing first slot was advertised as ready: %+v", status)
	}
	withMissing, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("slot-output=first-slot-missing"))
	f.ok(f.repo, "resume")
	f.waitDone(withMissing)
	if output := readFile(t, filepath.Join(degraded.Builders[1].OutputDir, "artifact")); output != "first-slot-missing" {
		t.Fatalf("missing slot interrupted its healthy peer: %q", output)
	}
	f.ok(f.repo, "pause")
	f.git(f.repo, "worktree", "move", moved, f.builder)
	f.ok(f.repo, "recover")
}

func TestBuilderPoolCrashAndSharedHold(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	f.ok(f.repo, "pause")
	holdA, holdB := f.releasePath("crash-a"), f.releasePath("crash-b")
	a, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("touch="+f.path("crash-a"), "await="+holdA))
	b, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("touch="+f.path("crash-b"), "await="+holdB))
	c, _ := f.submit(f.task, nil, fixtureArgv("touch="+f.path("after-crash")))
	f.ok(f.repo, "resume")
	f.awaitFile(f.path("crash-a"))
	f.awaitFile(f.path("crash-b"))
	for _, ref := range []string{a, b} {
		f.eventually("recorded launch "+ref, func() (bool, string) {
			job := f.job(ref)
			return job.StartedAt != nil, job.state()
		})
	}
	if pid := f.workerPID(); pid <= 0 {
		t.Fatal("worker PID missing")
	} else if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	f.waitWorkerExit()
	f.ok(f.repo, "resume")
	for _, ref := range []string{a, b} {
		if job, _ := f.waitDone(ref); job.Outcome != "failed" {
			t.Fatalf("orphaned job %s ended as %+v", ref, job)
		}
	}
	status := f.poolStatus()
	if !status.DispatchHeld || status.Builder.Health != model.BuilderBlocked ||
		status.Builders[0].BlockReason == nil || status.Builders[1].BlockReason == nil || f.job(c).Phase != "queued" {
		t.Fatalf("pool recovery lost ownership or prematurely dispatched: %+v", status)
	}

	f.release(holdA)
	f.release(holdB)
	f.eventually("recover both stopped slots", func() (bool, string) {
		r := f.run(f.repo, "recover")
		return r.code == 0, fmt.Sprint(r)
	})
	if job, _ := f.waitDone(c); job.Outcome != "succeeded" {
		t.Fatalf("pending successor ended as %+v", job)
	}
}

func TestBuilderPoolFixtureTiming(t *testing.T) {
	workload := []string{"sleep=2s"}
	for _, pool := range []bool{false, true} {
		t.Run(fmt.Sprintf("pool=%t", pool), func(t *testing.T) {
			f := newFixture(t)
			var opts []string
			if pool {
				f.initPool()
				opts = []string{"--isolated"}
			} else {
				f.initQueue(f.repo)
			}
			f.ok(f.repo, "pause")
			a, _ := f.submit(f.task, opts, fixtureArgv(workload...))
			b, _ := f.submit(f.task, opts, fixtureArgv(workload...))
			start := time.Now()
			f.ok(f.repo, "resume")
			first, _ := f.waitDone(a)
			second, _ := f.waitDone(b)
			if overlap := first.StartedAt.Before(*second.ExitedAt) && second.StartedAt.Before(*first.ExitedAt); overlap != pool {
				t.Fatalf("overlap=%v, first=%+v second=%+v", overlap, first, second)
			}
			t.Logf("two identical fixture jobs finished in %.2fs", time.Since(start).Seconds())
		})
	}
}

func TestDispatchGuardExpiresOnPoolPromotion(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	single := f.status().QueueToken
	f.ok(f.task, "pause", "--if-queue", single)
	f.initPool("--if-paused-single")
	pool := f.poolStatus().QueueToken
	if pool == "" || single == pool {
		t.Fatal("pool promotion kept the old dispatch token")
	}
	ref, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("say=queued"))
	refused := f.run(f.task, "resume", "--if-queue", single)
	if refused.code != 1 || !strings.Contains(refused.stderr, "queue changed") ||
		!f.poolStatus().Paused || f.job(ref).Phase != "queued" {
		t.Fatalf("a pre-upgrade control resumed the pool: %s", refused)
	}
	f.ok(f.repo, "resume", "--if-queue", pool)
	if job, _ := f.waitDone(ref); job.Outcome != "succeeded" {
		t.Fatalf("guarded pool dispatch: %+v", job)
	}
	var limited model.QueueStatus
	result := f.ok(f.task, "status", "--json", "--history-limit", "0")
	if err := json.Unmarshal([]byte(result.stdout), &limited); err != nil ||
		limited.OmittedHistory != 1 || limited.QueueToken != pool {
		t.Fatalf("history filtering changed the token: %v, %s", err, result)
	}
	f.ok(f.repo, "pause", "--if-queue", limited.QueueToken)
	if !f.poolStatus().Paused {
		t.Fatal("a filtered report did not authorize a pause of the same pool")
	}
}
