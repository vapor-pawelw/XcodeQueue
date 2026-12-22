package store

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestNewRequiresAbsoluteDirectory(t *testing.T) {
	if _, err := New("relative/state"); err == nil {
		t.Fatal("expected an error for a relative state directory")
	}
}

func TestDiagnosticSnapshotDoesNotCreateALock(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "job-01", request("test"), at(0))
	want := mustSnapshot(t, s)
	if err := os.Remove(s.LockPath()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.DiagnosticSnapshot(t.Context()); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("diagnostic read = %+v, %v", got, err)
	}
	if _, err := os.Lstat(s.LockPath()); !os.IsNotExist(err) {
		t.Fatal("diagnostic read created a lock", err)
	}
}

func TestInitializeIsIdempotentAndPreservesState(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	reg := registration(s.Dir(), model.BuilderDedicated)

	snap := mustSnapshot(t, s)
	if !snap.CheckoutVerified || snap.Paused || snap.Active != nil || snap.Block != nil ||
		snap.Maintenance != nil || len(snap.Jobs) != 0 || snap.Registration != reg {
		t.Fatalf("unexpected initial state: %+v", snap)
	}

	mustEnqueue(t, s, "job-01", request("test"), at(0))
	if err := s.Initialize(ctx, reg); err != nil {
		t.Fatalf("repeat initialize: %v", err)
	}
	if got := mustSnapshot(t, s); len(got.Jobs) != 1 {
		t.Fatalf("repeat initialize lost state: %+v", got.Jobs)
	}

	other := registration(s.Dir(), model.BuilderMain)
	wantErr(t, s.Initialize(ctx, other), ports.ErrRegistrationConflict)
	if got := mustSnapshot(t, s); got.Registration != reg {
		t.Fatal("conflicting initialize changed the registration")
	}

	bad := reg
	bad.Builder.Path = "relative"
	wantErr(t, newStoreAt(t, filepath.Join(t.TempDir(), "x")).Initialize(ctx, bad), ports.ErrInvalidTransition)
}

func TestMissingStateIsReportedWithoutCreatingIt(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "missing")
	s := newStoreAt(t, dir)

	_, err := s.Snapshot(ctx)
	wantErr(t, err, ports.ErrStateMissing)
	_, err = s.Enqueue(ctx, "job-01", request(), at(0))
	wantErr(t, err, ports.ErrStateMissing)
	_, err = s.Pause(ctx, false, at(0))
	wantErr(t, err, ports.ErrStateMissing)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("state directory should not be created: %v", err)
	}

	// An existing directory with only a lock file is still missing state.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = s.Snapshot(ctx)
	wantErr(t, err, ports.ErrStateMissing)
	wantErr(t, s.Resume(ctx), ports.ErrStateMissing)
	if _, err := os.Stat(s.StatePath()); !os.IsNotExist(err) {
		t.Fatal("a failed mutation must not create the state file")
	}
}

func TestEnqueueAssignsFIFOSequenceAndUTC(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	local := time.FixedZone("CET", 3600)
	for i, id := range []string{"job-c", "job-a", "job-b"} {
		job := mustEnqueue(t, s, id, request("test"), at(i).In(local))
		if job.Sequence != uint64(i+1) || job.Phase != model.PhaseQueued || job.Outcome != "" {
			t.Fatalf("unexpected admission: %+v", job)
		}
		if job.AdmittedAt.Location() != time.UTC || !job.AdmittedAt.Equal(at(i)) {
			t.Fatalf("admission time not UTC: %v", job.AdmittedAt)
		}
	}
	snap := mustSnapshot(t, s)
	var ids []string
	for _, j := range snap.Jobs {
		ids = append(ids, j.ID)
	}
	if !reflect.DeepEqual(ids, []string{"job-c", "job-a", "job-b"}) {
		t.Fatalf("jobs not in admission order: %v", ids)
	}
}

func TestEnqueueReplayAndConflicts(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	req := request("test", "-scheme", "Team App")
	req.RequestID = "agent-1"
	req.WaitTimeout = time.Minute
	req.RunTimeout = time.Hour
	first := mustEnqueue(t, s, "job-01", req, at(0))

	replay, err := s.Enqueue(ctx, "job-99", req, at(5))
	if err != nil || replay.Created || !reflect.DeepEqual(replay.Job, first) {
		t.Fatalf("replay = %+v, %v; want original job", replay, err)
	}

	variants := map[string]func(*model.JobRequest){
		"argv":         func(r *model.JobRequest) { r.Argv = append(r.Argv, "-quiet") },
		"commit":       func(r *model.JobRequest) { r.Source.Commit = commitB },
		"branch":       func(r *model.JobRequest) { r.Source.Branch = "other" },
		"worktree":     func(r *model.JobRequest) { r.Source.Worktree = "/Users/example/other" },
		"working dir":  func(r *model.JobRequest) { r.Source.WorkingDir = "App" },
		"wait timeout": func(r *model.JobRequest) { r.WaitTimeout = 2 * time.Minute },
		"run timeout":  func(r *model.JobRequest) { r.RunTimeout = 0 },
	}
	for name, change := range variants {
		t.Run(name, func(t *testing.T) {
			r := cloneRequest(req)
			change(&r)
			_, err := s.Enqueue(ctx, "job-98", r, at(6))
			wantErr(t, err, ports.ErrRequestConflict)
		})
	}

	// Candidate ID collisions are distinct from request replays.
	_, err = s.Enqueue(ctx, "job-01", request("build"), at(7))
	wantErr(t, err, ports.ErrJobIDConflict)
	plain := request("test", "-scheme", "Team App")
	_, err = s.Enqueue(ctx, "job-01", plain, at(7))
	wantErr(t, err, ports.ErrJobIDConflict)

	if snap := mustSnapshot(t, s); len(snap.Jobs) != 1 {
		t.Fatalf("rejected enqueues changed state: %+v", snap.Jobs)
	}
}

func TestEnqueueRejectsInvalidInput(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	cases := map[string]struct {
		id     string
		change func(*model.JobRequest)
	}{
		"empty id":         {"", nil},
		"slash in id":      {"jobs/1", nil},
		"dot id":           {".job", nil},
		"lock suffix":      {"job.lock", nil},
		"no argv":          {"job-1", func(r *model.JobRequest) { r.Argv = nil }},
		"empty program":    {"job-1", func(r *model.JobRequest) { r.Argv = []string{""} }},
		"short commit":     {"job-1", func(r *model.JobRequest) { r.Source.Commit = "abc123" }},
		"relative tree":    {"job-1", func(r *model.JobRequest) { r.Source.Worktree = "worktree" }},
		"escaping dir":     {"job-1", func(r *model.JobRequest) { r.Source.WorkingDir = "../x" }},
		"empty dir":        {"job-1", func(r *model.JobRequest) { r.Source.WorkingDir = "" }},
		"negative timeout": {"job-1", func(r *model.JobRequest) { r.RunTimeout = -time.Second }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := request("test")
			if tc.change != nil {
				tc.change(&r)
			}
			_, err := s.Enqueue(ctx, tc.id, r, at(0))
			wantErr(t, err, ports.ErrInvalidTransition)
		})
	}
	sha256 := request("test")
	sha256.Source.Commit = commitA + commitA[:24]
	mustEnqueue(t, s, "job-sha256", sha256, at(0))
}

func TestClaimChoosesOldestAndChecksGates(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	mustEnqueue(t, s, "job-02", request("two"), at(1))

	job := mustClaim(t, s, "lease-1", at(2))
	if job.ID != "job-01" || job.Phase != model.PhaseStaging || job.ClaimedAt == nil || !job.ClaimedAt.Equal(at(2)) {
		t.Fatalf("unexpected claim: %+v", job)
	}
	snap := mustSnapshot(t, s)
	if snap.Active == nil || snap.Active.Token != "lease-1" || snap.Active.JobID != "job-01" ||
		snap.CheckoutVerified || !reflect.DeepEqual(snap.Active.Journal, model.RecoveryJournal{}) {
		t.Fatalf("claim did not record the lease: %+v", snap)
	}

	res, err := s.Claim(ctx, "lease-2", at(3))
	if err != nil || res.Job != nil {
		t.Fatalf("second claim while active = %+v, %v", res, err)
	}
	_, err = s.Claim(ctx, "lease-1", at(3))
	wantErr(t, err, ports.ErrInvalidTransition)
	_, err = s.Claim(ctx, "", at(3))
	wantErr(t, err, ports.ErrInvalidTransition)

	if _, err := s.Finalize(ctx, "lease-1", Completion{Outcome: model.OutcomeSucceeded, FinishedAt: at(4),
		Process: stoppedResult(0), Safety: verified()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pause(ctx, false, at(5)); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.Claim(ctx, "lease-3", at(6)); res.Job != nil {
		t.Fatal("claimed while paused")
	}
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if job := mustClaim(t, s, "lease-4", at(7)); job.ID != "job-02" {
		t.Fatalf("claimed %s, want job-02", job.ID)
	}
}

func TestClaimExpiresWaitingJobsEvenWhenUnavailable(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	short := request("short")
	short.WaitTimeout = 10 * time.Second
	long := request("long")
	long.WaitTimeout = time.Hour
	mustEnqueue(t, s, "job-01", short, at(0))
	mustEnqueue(t, s, "job-02", long, at(1))
	mustEnqueue(t, s, "job-03", request("none"), at(2))
	if _, err := s.Pause(ctx, false, at(3)); err != nil {
		t.Fatal(err)
	}

	res, err := s.Claim(ctx, "lease-1", at(9))
	if err != nil || res.Job != nil || len(res.Expired) != 0 {
		t.Fatalf("before deadline: %+v, %v", res, err)
	}
	res, err = s.Claim(ctx, "lease-1", at(10))
	if err != nil || res.Job != nil || len(res.Expired) != 1 || res.Expired[0].ID != "job-01" {
		t.Fatalf("at deadline while paused: %+v, %v", res, err)
	}
	exp := jobByID(t, mustSnapshot(t, s), "job-01")
	if exp.Outcome != model.OutcomeTimedOut || exp.FinishedAt == nil || exp.Diagnostic == nil ||
		exp.Diagnostic.Code != "wait_timeout" || exp.ClaimedAt != nil {
		t.Fatalf("expired job: %+v", exp)
	}

	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if job := mustClaim(t, s, "lease-2", at(11)); job.ID != "job-02" {
		t.Fatalf("claimed %s, want job-02", job.ID)
	}
	// An active job is no longer waiting, so its deadline cannot expire it.
	res, err = s.Claim(ctx, "lease-3", at(7200))
	if err != nil || len(res.Expired) != 0 {
		t.Fatalf("active job expired: %+v, %v", res, err)
	}
}

func TestExpireWaitingLeavesActiveLeaseAndClaimChecksDeadlines(t *testing.T) {
	ctx := t.Context()
	s := newStore(t, model.BuilderDedicated)
	short := func(name string) model.JobRequest {
		req := request(name)
		req.WaitTimeout = 10 * time.Second
		return req
	}
	mustEnqueue(t, s, "active", short("active"), at(0))
	mustEnqueue(t, s, "expires-on-poll", short("expires-on-poll"), at(1))
	mustEnqueue(t, s, "expires-on-claim", short("expires-on-claim"), at(2))
	mustEnqueue(t, s, "next", request("next"), at(3))
	active := mustClaim(t, s, "lease-active", at(4))
	lease := mustSnapshot(t, s).Active

	s.hooks.beforeReplace = func() error {
		t.Error("expiry poll replaced state before any queued job was due")
		return nil
	}
	if expired, err := s.ExpireWaiting(ctx, at(10)); err != nil || len(expired) != 0 {
		t.Fatalf("before waiting deadline: %+v, %v", expired, err)
	}
	s.hooks.beforeReplace = nil
	expired, err := s.ExpireWaiting(ctx, at(11))
	if err != nil || len(expired) != 1 || expired[0].ID != "expires-on-poll" {
		t.Fatalf("at waiting deadline: %+v, %v", expired, err)
	}
	snap := mustSnapshot(t, newStoreAt(t, s.Dir()))
	waiting := jobByID(t, snap, "expires-on-poll")
	if waiting.Outcome != model.OutcomeTimedOut || waiting.ClaimedAt != nil ||
		waiting.FinishedAt == nil || !waiting.FinishedAt.Equal(at(11)) || waiting.Diagnostic == nil ||
		waiting.Diagnostic.Code != "wait_timeout" || !reflect.DeepEqual(waiting, expired[0]) {
		t.Fatalf("persisted timed-out job: %+v", waiting)
	}
	if snap.CheckoutVerified || !reflect.DeepEqual(snap.Active, lease) ||
		!reflect.DeepEqual(jobByID(t, snap, "active"), active) {
		t.Fatalf("expiry changed the active job or builder lease: %+v", snap)
	}

	if _, err := s.Finalize(ctx, lease.Token, Completion{Outcome: model.OutcomeSucceeded, FinishedAt: at(11),
		Process: stoppedResult(0), Safety: verified()}); err != nil {
		t.Fatal(err)
	}
	claim, err := s.Claim(ctx, "lease-next", at(12))
	if err != nil || claim.Job == nil || claim.Job.ID != "next" ||
		len(claim.Expired) != 1 || claim.Expired[0].ID != "expires-on-claim" {
		t.Fatalf("claim at the next deadline: %+v, %v", claim, err)
	}
}

func TestQueuedCancellation(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	for i, id := range []string{"job-01", "job-02", "job-03"} {
		mustEnqueue(t, s, id, request(id), at(i))
	}

	got, err := s.Cancel(ctx, "job-02", at(5))
	if err != nil || got.Outcome != model.OutcomeCancelled || got.Phase != "" ||
		got.FinishedAt == nil || !got.FinishedAt.Equal(at(5)) || got.ClaimedAt != nil {
		t.Fatalf("cancel queued = %+v, %v", got, err)
	}
	again, err := s.Cancel(ctx, "job-02", at(9))
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("cancel terminal changed the job: %+v, %v", again, err)
	}
	_, err = s.Cancel(ctx, "job-404", at(9))
	wantErr(t, err, ports.ErrJobNotFound)

	snap := mustSnapshot(t, s)
	if len(snap.Jobs) != 3 || snap.Jobs[0].Sequence != 1 || snap.Jobs[1].Sequence != 2 || snap.Jobs[2].Sequence != 3 {
		t.Fatalf("cancellation changed history or order: %+v", snap.Jobs)
	}
	if job := mustClaim(t, s, "lease-1", at(10)); job.ID != "job-01" {
		t.Fatalf("claimed %s", job.ID)
	}
	if _, err := s.Finalize(ctx, "lease-1", Completion{Outcome: model.OutcomeFailed, FinishedAt: at(11),
		Process: stoppedResult(1), Safety: verified()}); err != nil {
		t.Fatal(err)
	}
	if job := mustClaim(t, s, "lease-2", at(12)); job.ID != "job-03" {
		t.Fatalf("claimed %s, want job-03 after cancelled job-02", job.ID)
	}
}

func TestCancelIfQueuedOnlyWritesForAWaitingJob(t *testing.T) {
	ctx := t.Context()
	s := newStore(t, model.BuilderDedicated)
	for _, id := range []string{"active", "waiting", "next"} {
		mustEnqueue(t, s, id, request(id), at(0))
	}
	mustClaim(t, s, "lease", at(1))
	cancelled, err := s.CancelGuarded(ctx, ports.JobTarget{ID: "waiting"}, true, at(2))
	if err != nil || cancelled.Outcome != model.OutcomeCancelled || cancelled.Phase != "" ||
		cancelled.ClaimedAt != nil || cancelled.CancelRequestedAt == nil || !cancelled.CancelRequestedAt.Equal(at(2)) ||
		cancelled.FinishedAt == nil || !cancelled.FinishedAt.Equal(at(2)) {
		t.Fatalf("guarded cancellation: %+v, %v", cancelled, err)
	}
	before := mustSnapshot(t, s)
	s.hooks.beforeReplace = func() error {
		t.Error("refused cancellation attempted to replace state")
		return nil
	}
	for _, id := range []string{"active", "waiting"} {
		_, err := s.CancelGuarded(ctx, ports.JobTarget{ID: id}, true, at(3))
		wantErr(t, err, ports.ErrJobNotQueued)
		wantErr(t, err, ports.ErrInvalidTransition)
	}
	_, err = s.CancelGuarded(ctx, ports.JobTarget{ID: "missing"}, true, at(3))
	wantErr(t, err, ports.ErrJobNotFound)
	if after := mustSnapshot(t, s); !reflect.DeepEqual(before, after) {
		t.Fatalf("refused cancellation changed the queue: %+v", after)
	}
}

func TestControlTokenCheckedAgainstLockedAdmission(t *testing.T) {
	ctx := t.Context()
	s := newStore(t, model.BuilderDedicated)
	job := mustEnqueue(t, s, "job", request("build"), at(0))
	repo := mustSnapshot(t, s).Registration.Repository
	stale := job
	stale.AdmittedAt = stale.AdmittedAt.Add(time.Nanosecond)
	target := ports.JobTarget{ID: job.ID, ControlToken: stale.ControlToken(repo)}
	rejectWrites := func() {
		s.hooks.beforeReplace = func() error {
			t.Fatal("refusal attempted to write queue state")
			return nil
		}
	}
	rejectWrites()
	_, err := s.CancelGuarded(ctx, target, true, at(1))
	wantErr(t, err, ports.ErrInvalidTransition)
	s.hooks.beforeReplace = nil
	mustClaim(t, s, "lease", at(2))
	rejectWrites()
	_, err = s.CancelGuarded(ctx, target, false, at(3))
	wantErr(t, err, ports.ErrInvalidTransition)
	_, err = s.PauseIfActive(ctx, target, at(3))
	wantErr(t, err, ports.ErrInvalidTransition)
	s.hooks.beforeReplace = nil
	target.ControlToken = job.ControlToken(repo)
	active, err := s.CancelGuarded(ctx, target, false, at(4))
	if err != nil || active.CancelRequestedAt == nil {
		t.Fatalf("matching active cancellation: %+v, %v", active, err)
	}
}

func TestActiveCancellationSuppliesOutcome(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	mustEnqueue(t, s, "job-02", request("two"), at(0))
	mustClaim(t, s, "lease-1", at(1))

	got, err := s.Cancel(ctx, "job-01", at(2))
	if err != nil || got.Phase != model.PhaseStaging || got.Outcome != "" || got.CancelRequestedAt == nil {
		t.Fatalf("active cancel = %+v, %v", got, err)
	}
	again, _ := s.Cancel(ctx, "job-01", at(3))
	if !again.CancelRequestedAt.Equal(at(2)) {
		t.Fatal("repeated cancel moved the request time")
	}
	fin, err := s.Finalize(ctx, "lease-1", Completion{Outcome: model.OutcomeSucceeded, FinishedAt: at(4),
		Process: stoppedResult(0), Safety: verified()})
	if err != nil || fin.Outcome != model.OutcomeCancelled || fin.ExitCode == nil || *fin.ExitCode != 0 {
		t.Fatalf("finalize after cancel = %+v, %v", fin, err)
	}

	// A verified earlier run timeout keeps its own outcome.
	mustClaim(t, s, "lease-2", at(5))
	if _, err := s.Cancel(ctx, "job-02", at(6)); err != nil {
		t.Fatal(err)
	}
	res := stoppedResult(-1)
	res.StopReason = model.StopTimedOut
	fin, err = s.Finalize(ctx, "lease-2", Completion{Outcome: model.OutcomeTimedOut, FinishedAt: at(7),
		Process: res, Safety: verified()})
	if err != nil || fin.Outcome != model.OutcomeTimedOut {
		t.Fatalf("timeout before cancel = %+v, %v", fin, err)
	}
}

func TestActiveJobIdentity(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderMain)
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	mustEnqueue(t, s, "job-02", request("two"), at(1))
	mustClaim(t, s, "lease-1", at(2))

	busy := model.Diagnostic{Code: "builder_busy", Message: "The builder has tracked changes."}
	if _, err := s.Requeue(ctx, "lease-1", busy, at(3)); err != nil {
		t.Fatal(err)
	}
	if job := mustClaim(t, s, "lease-2", at(4)); job.ID != "job-01" {
		t.Fatalf("reclaimed %s", job.ID)
	}

	// Every operation from the previous claim of the same job is rejected.
	wantErr(t, s.UpdateActive(ctx, "lease-1", ActiveUpdate{Phase: model.PhaseRunning}), ports.ErrLeaseConflict)
	_, err := s.Requeue(ctx, "lease-1", busy, at(5))
	wantErr(t, err, ports.ErrLeaseConflict)
	_, err = s.Finalize(ctx, "lease-1", Completion{Outcome: model.OutcomeSucceeded, FinishedAt: at(5), Safety: verified()})
	wantErr(t, err, ports.ErrLeaseConflict)
	wantErr(t, s.UpdateActive(ctx, "", ActiveUpdate{}), ports.ErrLeaseConflict)

	snap := mustSnapshot(t, s)
	if snap.Active.Token != "lease-2" || snap.Active.JobID != "job-01" || jobByID(t, snap, "job-01").Phase != model.PhaseStaging {
		t.Fatalf("stale lease changed the active job: %+v", snap.Active)
	}
	if _, err := s.Finalize(ctx, "lease-2", Completion{Outcome: model.OutcomeSucceeded, FinishedAt: at(6),
		Process: stoppedResult(0), Safety: verified()}); err != nil {
		t.Fatal(err)
	}
	// A released lease cannot be reused for the next job.
	mustClaim(t, s, "lease-3", at(7))
	wantErr(t, s.UpdateActive(ctx, "lease-2", ActiveUpdate{Phase: model.PhaseRunning}), ports.ErrLeaseConflict)
}

func TestRequeueKeepsPositionAndHonorsCancellation(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderMain)
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	mustEnqueue(t, s, "job-02", request("two"), at(1))
	mustClaim(t, s, "lease-1", at(2))
	saved := &model.SavedCheckout{Commit: commitC, BranchRef: "refs/heads/main"}
	if err := s.UpdateActive(ctx, "lease-1", ActiveUpdate{Journal: &model.RecoveryJournal{SavedCheckout: saved}}); err != nil {
		t.Fatal(err)
	}

	busy := model.Diagnostic{Code: "builder_busy", Message: "The builder has tracked changes."}
	_, err := s.Requeue(ctx, "lease-1", model.Diagnostic{}, at(3))
	wantErr(t, err, ports.ErrInvalidTransition)
	job, err := s.Requeue(ctx, "lease-1", busy, at(3))
	if err != nil || job.Phase != model.PhaseQueued || job.ClaimedAt != nil || job.Sequence != 1 ||
		job.Diagnostic == nil || *job.Diagnostic != busy {
		t.Fatalf("requeue = %+v, %v", job, err)
	}
	snap := mustSnapshot(t, s)
	if snap.Active != nil || !snap.CheckoutVerified || snap.Jobs[0].ID != "job-01" {
		t.Fatalf("requeue state: %+v", snap)
	}

	job = mustClaim(t, s, "lease-2", at(4))
	if job.ID != "job-01" || job.Diagnostic != nil {
		t.Fatalf("head of queue not reclaimed cleanly: %+v", job)
	}
	// Once staging intent is durable, requeue is no longer allowed.
	if err := s.UpdateActive(ctx, "lease-2", ActiveUpdate{Journal: &model.RecoveryJournal{SavedCheckout: saved, StageStarted: true}}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Requeue(ctx, "lease-2", busy, at(5))
	wantErr(t, err, ports.ErrInvalidTransition)
	if _, err := s.Finalize(ctx, "lease-2", Completion{Outcome: model.OutcomeFailed, FinishedAt: at(6),
		Safety: verified()}); err != nil {
		t.Fatal(err)
	}

	// Persisted cancellation wins over requeue.
	mustClaim(t, s, "lease-3", at(7))
	if _, err := s.Pause(ctx, true, at(8)); err != nil {
		t.Fatal(err)
	}
	job, err = s.Requeue(ctx, "lease-3", busy, at(9))
	if err != nil || job.ID != "job-02" || job.Outcome != model.OutcomeCancelled || job.FinishedAt == nil {
		t.Fatalf("requeue after cancel = %+v, %v", job, err)
	}
	if snap := mustSnapshot(t, s); snap.Active != nil || !snap.CheckoutVerified {
		t.Fatalf("lease not released: %+v", snap)
	}
}

func TestUpdateActiveRecordsEvidenceMonotonically(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	mustClaim(t, s, "lease-1", at(1))
	saved := &model.SavedCheckout{Commit: commitC}
	proc := &model.ProcessIdentity{PID: 4242, GroupID: 4242, StartID: "start"}

	steps := []ActiveUpdate{
		{Journal: &model.RecoveryJournal{SavedCheckout: saved, StageStarted: true}},
		{Phase: model.PhaseCheckingAssets},
		{Phase: model.PhaseRunning, Journal: &model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, LaunchPending: true}},
		{Journal: &model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, Process: proc}, StartedAt: timePtr(at(5))},
		{LastOutputAt: timePtr(at(9))},
		{LastOutputAt: timePtr(at(7))}, // Older output does not move the time back.
	}
	for i, u := range steps {
		if err := s.UpdateActive(ctx, "lease-1", u); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	snap := mustSnapshot(t, s)
	job := jobByID(t, snap, "job-01")
	want := model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, Process: proc}
	if job.Phase != model.PhaseRunning || !job.StartedAt.Equal(at(5)) || !job.LastOutputAt.Equal(at(9)) ||
		!reflect.DeepEqual(snap.Active.Journal, want) {
		t.Fatalf("evidence: %+v %+v", job, snap.Active.Journal)
	}

	bad := map[string]ActiveUpdate{
		"backward phase":   {Phase: model.PhaseStaging},
		"queued phase":     {Phase: model.PhaseQueued},
		"unknown phase":    {Phase: "compiling"},
		"drop checkout":    {Journal: &model.RecoveryJournal{StageStarted: true, Process: proc}},
		"change checkout":  {Journal: &model.RecoveryJournal{SavedCheckout: &model.SavedCheckout{Commit: commitA}, StageStarted: true, Process: proc}},
		"withdraw staging": {Journal: &model.RecoveryJournal{SavedCheckout: saved, Process: proc}},
		"drop process":     {Journal: &model.RecoveryJournal{SavedCheckout: saved, StageStarted: true}},
		"change process":   {Journal: &model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, Process: &model.ProcessIdentity{PID: 1}}},
		"move start":       {StartedAt: timePtr(at(6))},
		"bad branch ref":   {Journal: &model.RecoveryJournal{SavedCheckout: &model.SavedCheckout{Commit: commitC, BranchRef: "main"}}},
	}
	for name, u := range bad {
		t.Run(name, func(t *testing.T) {
			wantErr(t, s.UpdateActive(ctx, "lease-1", u), ports.ErrInvalidTransition)
		})
	}
	if after := mustSnapshot(t, s); !reflect.DeepEqual(after, snap) {
		t.Fatal("rejected updates changed state")
	}

	stopped := want
	stopped.ProcessStopped = true
	if err := s.UpdateActive(ctx, "lease-1", ActiveUpdate{Phase: model.PhaseRestoring, Journal: &stopped, ExitedAt: timePtr(at(20))}); err != nil {
		t.Fatal(err)
	}
	wantErr(t, s.UpdateActive(ctx, "lease-1", ActiveUpdate{Journal: &want}), ports.ErrInvalidTransition)

	// Staging intent requires a saved checkout on the first write too.
	s2 := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s2, "job-01", request("one"), at(0))
	mustClaim(t, s2, "lease-1", at(1))
	wantErr(t, s2.UpdateActive(ctx, "lease-1", ActiveUpdate{Journal: &model.RecoveryJournal{StageStarted: true}}), ports.ErrInvalidTransition)
}

func TestFinalizeRecordsResultAndBlock(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderMain)
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	mustEnqueue(t, s, "job-02", request("two"), at(1))
	mustClaim(t, s, "lease-1", at(2))
	saved := &model.SavedCheckout{Commit: commitC, BranchRef: "refs/heads/main"}
	journal := model.RecoveryJournal{SavedCheckout: saved, StageStarted: true,
		Process: &model.ProcessIdentity{PID: 99, GroupID: 99, StartID: "s"}, ProcessStopped: true}
	if err := s.UpdateActive(ctx, "lease-1", ActiveUpdate{Phase: model.PhaseRunning, Journal: &journal,
		StartedAt: timePtr(at(3)), LastOutputAt: timePtr(at(4))}); err != nil {
		t.Fatal(err)
	}

	invalid := map[string]Completion{
		"no outcome":          {FinishedAt: at(9), Safety: verified()},
		"no finish":           {Outcome: model.OutcomeFailed, Safety: verified()},
		"unverified no code":  {Outcome: model.OutcomeFailed, FinishedAt: at(9)},
		"verified and reason": {Outcome: model.OutcomeFailed, FinishedAt: at(9), Safety: SafetyResult{CheckoutVerified: true, BlockReason: &model.Diagnostic{Code: "x"}}},
		"verified while live": {Outcome: model.OutcomeFailed, FinishedAt: at(9), Process: model.ProcessResult{Activity: model.ActivityLive}, Safety: verified()},
		"verified unverified": {Outcome: model.OutcomeFailed, FinishedAt: at(9), Process: model.ProcessResult{Activity: model.ActivityUnverified}, Safety: verified()},
	}
	for name, c := range invalid {
		t.Run(name, func(t *testing.T) {
			_, err := s.Finalize(ctx, "lease-1", c)
			wantErr(t, err, ports.ErrInvalidTransition)
		})
	}

	exit := 65
	exited := at(10)
	output := at(9)
	assets := []model.AssetDiagnostic{{Path: "Vendor/A.zip", ObjectID: "ab", Diagnostic: model.Diagnostic{Code: "missing_lfs_object"}}}
	job, err := s.Finalize(ctx, "lease-1", Completion{
		Outcome:          model.OutcomeFailed,
		FinishedAt:       at(12),
		Process:          model.ProcessResult{ExitedAt: &exited, LastOutputAt: &output, ExitCode: &exit, Activity: model.ActivityStopped},
		Diagnostic:       &model.Diagnostic{Code: "build_failed", Message: "xcodebuild failed."},
		AssetDiagnostics: assets,
		Safety:           blocked("unsafe_restore"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.Outcome != model.OutcomeFailed || job.Phase != "" || *job.ExitCode != 65 || !job.ExitedAt.Equal(at(10)) ||
		!job.LastOutputAt.Equal(at(9)) || !job.FinishedAt.Equal(at(12)) || job.Diagnostic.Code != "build_failed" ||
		!reflect.DeepEqual(job.AssetDiagnostics, assets) {
		t.Fatalf("finalized job: %+v", job)
	}

	snap := mustSnapshot(t, s)
	if snap.Active != nil || snap.CheckoutVerified || snap.Block == nil || snap.Block.Token != "lease-1" ||
		snap.Block.Diagnostic.Code != "unsafe_restore" || snap.Block.Active == nil ||
		!reflect.DeepEqual(snap.Block.Active.Journal, journal) || snap.Block.Active.JobID != "job-01" {
		t.Fatalf("block did not keep lease evidence: %+v", snap.Block)
	}
	if res, _ := s.Claim(ctx, "lease-2", at(13)); res.Job != nil {
		t.Fatal("claimed while blocked")
	}
	if _, err := s.Pause(ctx, false, at(13)); err != nil {
		t.Fatal(err)
	}
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if snap := mustSnapshot(t, s); snap.Block == nil {
		t.Fatal("resume cleared the block")
	}

	wantErr(t, s.ClearBlock(ctx, "lease-9"), ports.ErrLeaseConflict)
	if err := s.ClearBlock(ctx, "lease-1"); err != nil {
		t.Fatal(err)
	}
	wantErr(t, s.ClearBlock(ctx, "lease-1"), ports.ErrLeaseConflict)
	if snap := mustSnapshot(t, s); snap.Block != nil || !snap.CheckoutVerified {
		t.Fatalf("block not cleared: %+v", snap)
	}
	if job := mustClaim(t, s, "lease-2", at(14)); job.ID != "job-02" {
		t.Fatalf("claimed %s", job.ID)
	}
}

func TestFirstSnapshotRechecksMaintenanceBeforeFormatWrite(t *testing.T) {
	ctx := t.Context()
	s := newStore(t, model.BuilderDedicated)
	if _, err := s.Pause(ctx, false, at(0)); err != nil {
		t.Fatal(err)
	}
	lease := model.MaintenanceLease{Token: "m-1", Owner: model.ProcessIdentity{PID: 77, GroupID: 77, StartID: "s"}}
	if err := s.AcquireMaintenance(ctx, lease); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, s.StatePath())
	req := request("build")
	req.SourceMode = model.SourceSnapshot
	_, err := s.Enqueue(ctx, "job-01", req, at(1))
	wantErr(t, err, ports.ErrStateUpgradeBusy)
	if got := readFile(t, s.StatePath()); !reflect.DeepEqual(got, before) {
		t.Fatal("snapshot refusal modified the state held for maintenance")
	}
}

func TestMaintenanceAdmission(t *testing.T) {
	ctx := context.Background()
	owner := model.ProcessIdentity{PID: 77, GroupID: 77, StartID: "s"}
	lease := func(tok string) model.MaintenanceLease { return model.MaintenanceLease{Token: tok, Owner: owner} }

	main := newStore(t, model.BuilderMain)
	if _, err := main.Pause(ctx, false, at(0)); err != nil {
		t.Fatal(err)
	}
	wantErr(t, main.AcquireMaintenance(ctx, lease("m-1")), ports.ErrMaintenanceDenied)

	s := newStore(t, model.BuilderDedicated)
	wantErr(t, s.AcquireMaintenance(ctx, lease("m-1")), ports.ErrMaintenanceDenied) // Not paused.
	wantErr(t, s.AcquireMaintenance(ctx, lease("")), ports.ErrInvalidTransition)

	mustEnqueue(t, s, "job-01", request("one"), at(0))
	mustEnqueue(t, s, "job-02", request("two"), at(1))
	mustClaim(t, s, "lease-1", at(2))
	if _, err := s.Pause(ctx, false, at(3)); err != nil {
		t.Fatal(err)
	}
	wantErr(t, s.AcquireMaintenance(ctx, lease("m-1")), ports.ErrMaintenanceDenied) // Active job.
	if _, err := s.Finalize(ctx, "lease-1", Completion{Outcome: model.OutcomeSucceeded, FinishedAt: at(4),
		Process: stoppedResult(0), Safety: blocked("unsafe_restore")}); err != nil {
		t.Fatal(err)
	}
	wantErr(t, s.AcquireMaintenance(ctx, lease("m-1")), ports.ErrMaintenanceDenied) // Blocked.
	if err := s.ClearBlock(ctx, "lease-1"); err != nil {
		t.Fatal(err)
	}

	if err := s.AcquireMaintenance(ctx, lease("m-1")); err != nil {
		t.Fatal(err)
	}
	if err := s.AcquireMaintenance(ctx, lease("m-1")); err != nil {
		t.Fatalf("retry by the holder: %v", err)
	}
	wantErr(t, s.AcquireMaintenance(ctx, lease("m-2")), ports.ErrMaintenanceDenied)
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.Claim(ctx, "lease-2", at(5)); res.Job != nil {
		t.Fatal("claimed during maintenance")
	}
	_, err := s.Claim(ctx, "m-1", at(5))
	wantErr(t, err, ports.ErrInvalidTransition)

	wantErr(t, s.EndMaintenance(ctx, "m-2", verified()), ports.ErrLeaseConflict)
	wantErr(t, s.EndMaintenance(ctx, "m-1", SafetyResult{}), ports.ErrInvalidTransition)
	if err := s.EndMaintenance(ctx, "m-1", blocked("cleanup_partial")); err != nil {
		t.Fatal(err)
	}
	snap := mustSnapshot(t, s)
	if snap.Maintenance != nil || snap.Block == nil || snap.Block.Token != "m-1" ||
		snap.Block.Maintenance == nil || *snap.Block.Maintenance != lease("m-1") || snap.CheckoutVerified {
		t.Fatalf("maintenance block: %+v", snap)
	}
	if err := s.ClearBlock(ctx, "m-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pause(ctx, false, at(6)); err != nil {
		t.Fatal(err)
	}
	if err := s.AcquireMaintenance(ctx, lease("m-3")); err != nil {
		t.Fatal(err)
	}
	if err := s.EndMaintenance(ctx, "m-3", verified()); err != nil {
		t.Fatal(err)
	}
	if snap := mustSnapshot(t, s); snap.Maintenance != nil || snap.Block != nil || !snap.CheckoutVerified {
		t.Fatalf("after verified maintenance: %+v", snap)
	}
}

func TestPauseAndResume(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderMain)
	id, err := s.Pause(ctx, true, at(0))
	if err != nil || id != "" {
		t.Fatalf("idle abort = %q, %v", id, err)
	}
	mustEnqueue(t, s, "job-01", request("one"), at(1))
	mustEnqueue(t, s, "job-02", request("two"), at(2))
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	mustClaim(t, s, "lease-1", at(3))

	id, err = s.Pause(ctx, false, at(4))
	if err != nil || id != "" {
		t.Fatalf("pause without abort = %q, %v", id, err)
	}
	if j := jobByID(t, mustSnapshot(t, s), "job-01"); j.CancelRequestedAt != nil {
		t.Fatal("pause without abort cancelled the active job")
	}
	id, err = s.Pause(ctx, true, at(5))
	if err != nil || id != "job-01" {
		t.Fatalf("abort = %q, %v", id, err)
	}
	snap := mustSnapshot(t, s)
	if !snap.Paused || !jobByID(t, snap, "job-01").CancelRequestedAt.Equal(at(5)) ||
		jobByID(t, snap, "job-02").Phase != model.PhaseQueued || jobByID(t, snap, "job-02").CancelRequestedAt != nil {
		t.Fatalf("abort state: %+v", snap)
	}
}

func TestContextBoundsLockWait(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	other := newStoreAt(t, s.Dir())
	held, err := other.acquireLock(context.Background(), lockExclusive)
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err = s.Enqueue(ctx, "job-01", request("one"), at(0))
	wantErr(t, err, context.DeadlineExceeded)
	_, err = s.Snapshot(ctx)
	wantErr(t, err, context.DeadlineExceeded)

	held.release()
	mustEnqueue(t, s, "job-01", request("one"), at(0))
}

func TestSetPausedValidatesRegistrationInsideMutation(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	before := mustSnapshot(t, s)
	token := before.DispatchToken()
	for _, paused := range []bool{true, false} {
		for _, bad := range []string{"", token + "-stale"} {
			if err := s.SetPausedIfQueue(t.Context(), paused, bad); err == nil {
				t.Fatalf("accepted stale token %q", bad)
			}
			if got := mustSnapshot(t, s); !reflect.DeepEqual(before, got) {
				t.Fatalf("refused dispatch changed the queue: %+v", got)
			}
		}
		if err := s.SetPausedIfQueue(t.Context(), paused, token); err != nil {
			t.Fatal(err)
		}
		before = mustSnapshot(t, s)
		if before.Paused != paused || before.DispatchToken() != token {
			t.Fatalf("unexpected dispatch result: %+v", before)
		}
	}
}

func TestResumeIdleRechecksQueueInTransaction(t *testing.T) {
	ctx := t.Context()
	s := newStore(t, model.BuilderDedicated)
	token := mustSnapshot(t, s).DispatchToken()
	wantErr(t, s.ResumeIdle(ctx, token), ports.ErrInvalidTransition)
	if _, err := s.Pause(ctx, false, at(0)); err != nil {
		t.Fatal(err)
	}
	wantErr(t, s.ResumeIdle(ctx, ""), ports.ErrInvalidTransition)
	wantErr(t, s.ResumeIdle(ctx, "another-queue"), ports.ErrInvalidTransition)
	lease := model.MaintenanceLease{Token: "clean", Owner: model.ProcessIdentity{PID: 77, GroupID: 77, StartID: "s"}}
	if err := s.AcquireMaintenance(ctx, lease); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, s.StatePath())
	wantErr(t, s.ResumeIdle(ctx, token), ports.ErrInvalidTransition)
	if !bytes.Equal(before, readFile(t, s.StatePath())) {
		t.Fatal("refusal changed the queue during maintenance")
	}
	if err := s.EndMaintenance(ctx, lease.Token, verified()); err != nil {
		t.Fatal(err)
	}
	if err := s.ResumeIdle(ctx, token); err != nil || mustSnapshot(t, s).Paused {
		t.Fatalf("idle resume: %v", err)
	}
}
