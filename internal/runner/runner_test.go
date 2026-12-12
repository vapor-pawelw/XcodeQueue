package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestFullLifecycle(t *testing.T) {
	var gotPaths []string
	h := newHarness(t, func(o *Options) {
		o.RequiredPaths = func(_ context.Context, _ model.Registration, job model.Job) ([]string, error) {
			return []string{"Vendor/" + job.ID}, nil
		}
	})
	h.proc.set(func(p *fakeProcess) { p.behave = waitForever })
	h.enqueue("job-1", func(r *model.JobRequest) { r.Source.WorkingDir = "App/Sub" })
	h.activate()

	// A synced launch update may take longer than a short-lived fake child.
	// Keep it running until the worker has recorded the observed output.
	child := h.proc.handle(0)
	output := time.Now().UTC()
	child.output.Store(&output)
	h.waitFor("job-1 output timestamp", func(s model.QueueSnapshot) bool {
		j := findJob(s, "job-1")
		return j != nil && j.LastOutputAt != nil && j.LastOutputAt.Equal(output)
	})
	child.exit(0)
	job := h.waitTerminal("job-1")
	h.waitWorkers() // Ref release follows the terminal state transaction.
	if job.Outcome != model.OutcomeSucceeded || job.ExitCode == nil || *job.ExitCode != 0 {
		t.Fatalf("unexpected outcome %+v", job)
	}
	if job.StartedAt == nil || job.ExitedAt == nil || job.LastOutputAt == nil || job.ClaimedAt == nil {
		t.Fatalf("missing timestamps: %+v", job)
	}
	if got := h.co.callList(); got != "preflight,stage,restore" {
		t.Fatalf("checkout calls %s", got)
	}
	spec := h.proc.spec(0)
	if spec.Directory != filepath.Join(h.reg.Builder.Path, "App", "Sub") || spec.Log.JobID != "job-1" ||
		spec.Log.StateDir != h.dir || !reflect.DeepEqual(spec.Argv, []string{"build", "job-1"}) {
		t.Fatalf("unexpected spec %+v", spec)
	}
	gotPaths = h.assets.paths[0]
	if !reflect.DeepEqual(gotPaths, []string{"Vendor/job-1"}) {
		t.Fatalf("required paths %v", gotPaths)
	}
	snap := h.snapshot()
	if snap.Active != nil || snap.Block != nil || !snap.CheckoutVerified {
		t.Fatalf("builder not released: %+v", snap)
	}
	if h.repo.pinned("job-1") || h.co.isStaged() {
		t.Fatal("pin or staged checkout left behind")
	}
	if h.spawns.Load() != 1 {
		t.Fatalf("spawned %d workers", h.spawns.Load())
	}
}

func TestFailureAndTimeoutOutcomes(t *testing.T) {
	h := newHarness(t)
	h.enqueue("fail")
	h.enqueue("slow", func(r *model.JobRequest) { r.RunTimeout = time.Minute })
	var n atomic.Int32
	h.proc.set(func(p *fakeProcess) {
		p.behave = func(f *fakeHandle) {
			if n.Add(1) == 1 {
				f.exit(3)
				return
			}
			f.finish(model.ProcessResult{StopReason: model.StopTimedOut, Activity: model.ActivityStopped}, nil)
		}
	})
	h.activate()
	if j := h.waitTerminal("fail"); j.Outcome != model.OutcomeFailed || *j.ExitCode != 3 {
		t.Fatalf("fail: %+v", j)
	}
	if j := h.waitTerminal("slow"); j.Outcome != model.OutcomeTimedOut {
		t.Fatalf("slow: %+v", j)
	}
	if h.proc.spec(1).RunTimeout != time.Minute {
		t.Fatal("run timeout not passed to the process")
	}
	if !h.snapshot().CheckoutVerified {
		t.Fatal("builder not verified")
	}
}

func TestWaitingDeadlineExpiresWhileBuilderIsLeased(t *testing.T) {
	for _, tc := range []struct {
		name        string
		phase       model.JobPhase
		orphan      bool
		wantOutcome model.JobOutcome
	}{
		{"running", model.PhaseRunning, false, model.OutcomeSucceeded},
		{"restoring after cancellation", model.PhaseRestoring, false, model.OutcomeCancelled},
		{"restoring an orphaned lease", model.PhaseRestoring, true, model.OutcomeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restoring, releaseRestore := make(chan struct{}), make(chan struct{})
			var clockOffset atomic.Int64
			h := newHarness(t, func(o *Options) {
				o.Now = func() time.Time { return time.Now().Add(time.Duration(clockOffset.Load())) }
				if tc.phase == model.PhaseRestoring {
					o.Checkpoint = func(ctx context.Context, id string, cp Checkpoint) {
						if id == "job-1" && cp == CheckpointRestore {
							close(restoring)
							select {
							case <-releaseRestore:
							case <-t.Context().Done():
							case <-ctx.Done():
							}
						}
					}
				}
			})
			h.proc.set(func(p *fakeProcess) { p.behave = waitForever })
			h.enqueue("job-1", func(req *model.JobRequest) { req.WaitTimeout = time.Hour })
			if tc.orphan {
				h.orphan(model.RecoveryJournal{
					SavedCheckout: &model.SavedCheckout{Commit: baseCommit},
					StageStarted:  true,
				}, model.PhaseRestoring, false)
			}
			h.activate()
			wantLaunches := 0
			if !tc.orphan {
				h.proc.handle(0)
				wantLaunches = 1
				if tc.phase == model.PhaseRestoring {
					if _, err := h.store.Cancel(t.Context(), "job-1", time.Now()); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.phase == model.PhaseRestoring {
				select {
				case <-restoring:
				case <-time.After(5 * time.Second):
					t.Fatal("job did not reach restoration")
				}
			}
			queued := h.enqueue("job-2", func(req *model.JobRequest) { req.WaitTimeout = time.Hour })
			if queued.Phase != model.PhaseQueued || !h.repo.pinned("job-2") {
				t.Fatalf("job was not admitted as queued with a pin: %+v", queued)
			}
			clockOffset.Store(int64(2 * time.Hour))
			snap := h.waitFor("queued timeout and pin release with builder leased", func(s model.QueueSnapshot) bool {
				return findJob(s, "job-2").Outcome != "" && !h.repo.pinned("job-2")
			})
			timedOut := findJob(snap, "job-2")
			if timedOut.Outcome != model.OutcomeTimedOut || timedOut.ClaimedAt != nil ||
				timedOut.Diagnostic == nil || timedOut.Diagnostic.Code != "wait_timeout" {
				t.Fatalf("unexpected waiting job: %+v", timedOut)
			}
			active := findJob(snap, "job-1")
			if snap.Active == nil || snap.Active.JobID != active.ID || active.Phase != tc.phase ||
				!h.repo.pinned(active.ID) || h.proc.launches() != wantLaunches {
				t.Fatalf("expiry changed the active job or dispatched a second job: %+v", snap)
			}

			if tc.phase == model.PhaseRestoring {
				close(releaseRestore)
			} else {
				h.proc.handle(0).exit(0)
			}
			if job := h.waitTerminal("job-1"); job.Outcome != tc.wantOutcome {
				t.Fatalf("unexpected active job outcome: %+v", job)
			}
			h.waitWorkers()
			if h.proc.launches() != wantLaunches {
				t.Fatal("expired job launched after the lease was released")
			}
		})
	}
}

func TestCancellationBeforeLaunch(t *testing.T) {
	cases := []struct {
		name        string
		cp          Checkpoint
		wantCalls   string
		wantAssets  int
		blockAssets bool
	}{
		{"before preflight", CheckpointClaimed, "", 0, false},
		{"after staging", CheckpointStaged, "preflight,stage,restore", 0, false},
		{"during asset check", "", "preflight,stage,restore", 1, true},
		{"before launch", CheckpointLaunch, "preflight,stage,restore", 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reached := make(chan struct{})
			h := newHarness(t, func(o *Options) {
				o.Checkpoint = func(ctx context.Context, id string, cp Checkpoint) {
					if cp == tc.cp && id == "job-1" {
						close(reached)
						<-ctx.Done()
					}
				}
			})
			if tc.blockAssets {
				h.assets.set(func(ctx context.Context) ([]model.AssetDiagnostic, error) {
					close(reached)
					<-ctx.Done()
					return nil, ctx.Err()
				})
			}
			h.enqueue("job-1")
			h.enqueue("job-2")
			h.activate()
			<-reached
			// Pause first so the next job stays queued after cancellation.
			if _, err := h.store.Pause(t.Context(), true, time.Now()); err != nil {
				t.Fatal(err)
			}
			job := h.waitTerminal("job-1")
			if job.Outcome != model.OutcomeCancelled || job.StartedAt != nil {
				t.Fatalf("job-1: %+v", job)
			}
			if got := h.co.callList(); got != tc.wantCalls && !(tc.wantCalls == "" && got == "") {
				t.Fatalf("checkout calls %q, want %q", got, tc.wantCalls)
			}
			if h.proc.launches() != 0 || h.assets.count() != tc.wantAssets {
				t.Fatalf("launches %d, asset checks %d", h.proc.launches(), h.assets.calls)
			}
			h.waitWorkers()
			snap := h.snapshot()
			if !snap.CheckoutVerified || snap.Block != nil || findJob(snap, "job-2").Phase != model.PhaseQueued {
				t.Fatalf("unexpected state %+v", snap)
			}
			if h.repo.pinned("job-1") || !h.repo.pinned("job-2") {
				t.Fatal("pins not released for the cancelled job only")
			}
		})
	}
}

func TestSingleBuilderCancelledUnverifiedPreflight(t *testing.T) {
	h := newHarness(t)
	h.co.set(func(c *fakeCheckout) {
		c.preflight = func() error {
			// Cancellation and an unverified lock reach the worker together.
			// A later successful lock probe cannot erase the failed preflight.
			if _, err := h.store.Pause(t.Context(), true, time.Now()); err != nil {
				t.Error(err)
			}
			return checkoutlock.ErrUnverified
		}
	})
	h.enqueue("job-1")
	h.activate()
	job := h.waitTerminal("job-1")
	h.waitWorkers()
	snap := h.snapshot()
	if job.Outcome != model.OutcomeCancelled || snap.CheckoutVerified || snap.Block == nil ||
		snap.Block.Diagnostic.Code != "checkout_activity_unverified" || !h.repo.pinned(job.ID) ||
		h.co.callList() != "preflight" || h.proc.launches() != 0 {
		t.Fatalf("cancellation lost evidence of an unverified checkout: %+v", snap)
	}
}

func TestAbortDuringRun(t *testing.T) {
	h := newHarness(t)
	h.proc.set(func(p *fakeProcess) { p.behave = waitForever })
	h.enqueue("job-1")
	h.enqueue("job-2")
	h.activate()
	handle := h.proc.handle(0)
	h.waitFor("running", func(s model.QueueSnapshot) bool { return findJob(s, "job-1").Phase == model.PhaseRunning })
	id, err := h.store.Pause(t.Context(), true, time.Now())
	if err != nil || id != "job-1" {
		t.Fatalf("pause: %q %v", id, err)
	}
	job := h.waitTerminal("job-1")
	select {
	case <-handle.stopReq:
	default:
		t.Fatal("child was not stopped")
	}
	if job.Outcome != model.OutcomeCancelled {
		t.Fatalf("job-1: %+v", job)
	}
	h.waitWorkers()
	snap := h.snapshot()
	if !snap.Paused || !snap.CheckoutVerified || findJob(snap, "job-2").ClaimedAt != nil || h.proc.launches() != 1 {
		t.Fatalf("next job dispatched or builder unsafe: %+v", snap)
	}
	if h.co.count("restore") != 1 {
		t.Fatal("checkout was not restored")
	}
	if err := h.store.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.proc.set(func(p *fakeProcess) { p.behave = nil })
	h.activate()
	if j := h.waitTerminal("job-2"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job-2: %+v", j)
	}
}

func TestCancelActiveJob(t *testing.T) {
	h := newHarness(t)
	h.proc.set(func(p *fakeProcess) { p.behave = waitForever })
	h.enqueue("job-1")
	h.enqueue("job-2")
	h.activate()
	h.proc.handle(0)
	h.proc.set(func(p *fakeProcess) { p.behave = nil })
	if _, err := h.store.Cancel(t.Context(), "job-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if j := h.waitTerminal("job-1"); j.Outcome != model.OutcomeCancelled {
		t.Fatalf("job-1: %+v", j)
	}
	// Cancelling one job does not pause the queue.
	if j := h.waitTerminal("job-2"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job-2: %+v", j)
	}
}

func TestUnverifiedStopBlocksWithoutRestore(t *testing.T) {
	h := newHarness(t)
	unverified := &model.ProcessResult{StopReason: model.StopRequested, Activity: model.ActivityUnverified,
		Diagnostic: &model.Diagnostic{Code: "tool_activity_unverified", Message: "bazel check reported unverified"}}
	h.proc.set(func(p *fakeProcess) { p.behave = waitForever; p.onStop = unverified })
	h.enqueue("job-1")
	h.enqueue("job-2")
	h.activate()
	h.proc.handle(0)
	h.proc.set(func(p *fakeProcess) { p.behave, p.onStop = nil, nil })
	h.waitFor("running", func(s model.QueueSnapshot) bool { return findJob(s, "job-1").Phase == model.PhaseRunning })
	if _, err := h.store.Cancel(t.Context(), "job-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	job := h.waitTerminal("job-1")
	h.waitWorkers()
	snap := h.snapshot()
	if job.Outcome != model.OutcomeCancelled || snap.Block == nil || snap.Block.Diagnostic.Code != "process_unverified" {
		t.Fatalf("expected a cancelled job and a process block: %+v %+v", job, snap.Block)
	}
	if h.co.count("restore") != 0 || !h.co.isStaged() {
		t.Fatal("checkout must not be restored under unverified activity")
	}
	if !h.repo.pinned("job-1") || findJob(snap, "job-2").ClaimedAt != nil {
		t.Fatal("pin released or next job dispatched under a block")
	}
	if j := snap.Block.Active.Journal; j.Process == nil || j.ProcessStopped || !j.StageStarted {
		t.Fatalf("block lost lease evidence: %+v", j)
	}

	// Recovery inspects the recorded identity and keeps the block until
	// termination is independently verified.
	h.proc.set(func(p *fakeProcess) {
		p.inspect = func(*model.ProcessIdentity) (model.ProcessActivity, error) {
			return model.ActivityUnverified, errors.New("bazel: no tool check is configured")
		}
	})
	if err := h.r.Recover(t.Context(), h.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
		t.Fatalf("recover: %v", err)
	}
	if h.co.count("restore") != 0 || h.snapshot().Block == nil {
		t.Fatal("recovery restored or cleared an unverified builder")
	}
	h.proc.set(func(p *fakeProcess) { p.inspect = nil })
	if err := h.r.Recover(t.Context(), h.reg); err != nil {
		t.Fatal(err)
	}
	if h.co.count("restore") != 1 || h.repo.pinned("job-1") {
		t.Fatal("verified recovery must restore and release the ref")
	}
	if j := h.waitTerminal("job-2"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job-2 after recovery: %+v", j)
	}
}

func TestUnsafeRestoreBlocksUntilRecovered(t *testing.T) {
	h := newHarness(t)
	restoreErr := errors.New("original branch moved")
	h.co.set(func(c *fakeCheckout) { c.restore = func() error { return restoreErr } })
	h.enqueue("job-1")
	h.enqueue("job-2")
	h.activate()
	job := h.waitTerminal("job-1")
	h.waitWorkers()
	snap := h.snapshot()
	if job.Outcome != model.OutcomeSucceeded || snap.Block == nil || snap.Block.Diagnostic.Code != "restore_failed" {
		t.Fatalf("job outcome must be independent of the block: %+v %+v", job, snap.Block)
	}
	if !h.repo.pinned("job-1") || findJob(snap, "job-2").ClaimedAt != nil || h.proc.launches() != 1 {
		t.Fatal("unsafe restore must keep the pin and stop dispatch")
	}
	// Activation does not dispatch from a blocked builder.
	h.activate()
	h.waitWorkers()
	if findJob(h.snapshot(), "job-2").ClaimedAt != nil {
		t.Fatal("dispatched from a blocked builder")
	}

	if err := h.r.Recover(t.Context(), h.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
		t.Fatalf("recover with unsafe checkout: %v", err)
	}
	if h.snapshot().Block == nil {
		t.Fatal("block cleared without a verified restore")
	}
	h.co.set(func(c *fakeCheckout) { c.restore = nil })
	if err := h.r.Recover(t.Context(), h.reg); err != nil {
		t.Fatal(err)
	}
	if err := h.r.Recover(t.Context(), h.reg); err != nil {
		t.Fatalf("recover must be idempotent on a safe queue: %v", err)
	}
	if h.repo.pinned("job-1") {
		t.Fatal("ref not released after recovery")
	}
	if j := h.waitTerminal("job-2"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job-2: %+v", j)
	}
}

func TestBusyBuilderRequeuesAtHead(t *testing.T) {
	h := newHarness(t)
	busy := make(chan bool, 1)
	busy <- true
	h.co.set(func(c *fakeCheckout) {
		c.preflight = func() error {
			b := <-busy
			busy <- b
			if b {
				return fmt.Errorf("%w: unstaged change in base.txt", ports.ErrBuilderBusy)
			}
			return nil
		}
	})
	first := h.enqueue("job-1")
	h.enqueue("job-2")
	h.activate()
	snap := h.waitFor("busy diagnostic", func(s model.QueueSnapshot) bool {
		j := findJob(s, "job-1")
		return j.Diagnostic != nil && j.Phase == model.PhaseQueued
	})
	job := *findJob(snap, "job-1")
	if job.Diagnostic.Code != "builder_busy" || job.Sequence != first.Sequence || job.ClaimedAt != nil {
		t.Fatalf("unexpected requeue %+v", job)
	}
	if !snap.CheckoutVerified || snap.Block != nil || findJob(snap, "job-2").ClaimedAt != nil {
		t.Fatalf("requeue must keep FIFO and a healthy builder: %+v", snap)
	}
	// The worker rechecks at a bounded interval instead of spinning.
	time.Sleep(200 * time.Millisecond)
	if n := h.co.count("preflight"); n < 2 || n > 8 {
		t.Fatalf("preflight ran %d times in 200ms with a 40ms recheck", n)
	}
	if h.co.count("stage") != 0 {
		t.Fatal("busy builder was mutated")
	}
	<-busy
	busy <- false
	if j := h.waitTerminal("job-1"); j.Outcome != model.OutcomeSucceeded || j.Diagnostic != nil {
		t.Fatalf("job-1: %+v", j)
	}
	h.waitTerminal("job-2")
	if h.proc.spec(0).Log.JobID != "job-1" {
		t.Fatal("job-2 overtook the requeued head job")
	}
}

func TestCancelBusyRequeuedJob(t *testing.T) {
	h := newHarness(t)
	h.co.set(func(c *fakeCheckout) { c.preflight = func() error { return ports.ErrBuilderBusy } })
	h.enqueue("job-1")
	h.activate()
	h.waitFor("requeue", func(s model.QueueSnapshot) bool { return findJob(s, "job-1").Diagnostic != nil })
	if _, err := h.store.Cancel(t.Context(), "job-1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if j := h.waitTerminal("job-1"); j.Outcome != model.OutcomeCancelled {
		t.Fatalf("job-1: %+v", j)
	}
	h.waitWorkers()
}

func TestAssetFailurePreventsLaunch(t *testing.T) {
	h := newHarness(t)
	diag := model.AssetDiagnostic{Path: "Vendor/a.bin", ObjectID: "abc", Diagnostic: model.Diagnostic{Code: "missing_lfs_object", Message: "missing"}}
	h.assets.set(func(context.Context) ([]model.AssetDiagnostic, error) {
		return []model.AssetDiagnostic{diag}, ports.ErrAssetsMissing
	})
	h.enqueue("job-1")
	h.activate()
	job := h.waitTerminal("job-1")
	if job.Outcome != model.OutcomeFailed || job.Diagnostic.Code != "assets_missing" ||
		len(job.AssetDiagnostics) != 1 || job.AssetDiagnostics[0].Path != "Vendor/a.bin" {
		t.Fatalf("job: %+v", job)
	}
	if h.proc.launches() != 0 || h.co.count("restore") != 1 || !h.snapshot().CheckoutVerified {
		t.Fatal("asset failure must restore without launching")
	}
}

func TestStageAndLaunchFailuresRestore(t *testing.T) {
	h := newHarness(t)
	h.co.set(func(c *fakeCheckout) { c.stage = func() error { return errors.New("checkout failed") } })
	h.enqueue("stage")
	h.activate()
	if j := h.waitTerminal("stage"); j.Diagnostic == nil || j.Diagnostic.Code != "stage_failed" {
		t.Fatalf("stage: %+v", j)
	}
	h.co.set(func(c *fakeCheckout) { c.stage = nil })
	h.proc.set(func(p *fakeProcess) {
		p.startErr = func() (ports.LaunchResult, error) {
			return ports.LaunchResult{Activity: model.ActivityStopped}, errors.New("no such file")
		}
	})
	h.enqueue("launch")
	h.activate()
	if j := h.waitTerminal("launch"); j.Diagnostic == nil || j.Diagnostic.Code != "launch_failed" {
		t.Fatalf("launch: %+v", j)
	}
	if h.co.count("restore") != 2 || !h.snapshot().CheckoutVerified {
		t.Fatal("failures must restore the checkout")
	}
	// A launch failure that cannot verify absence blocks without restoring.
	h.proc.set(func(p *fakeProcess) {
		p.startErr = func() (ports.LaunchResult, error) {
			return ports.LaunchResult{Activity: model.ActivityUnverified}, errors.New("interrupted")
		}
	})
	h.enqueue("unverified")
	h.activate()
	h.waitTerminal("unverified")
	if b := h.snapshot().Block; b == nil || b.Diagnostic.Code != "process_unverified" || h.co.count("restore") != 2 {
		t.Fatalf("block %+v", b)
	}
}

func TestStateRequiredPaths(t *testing.T) {
	dir := t.TempDir()
	reg := model.Registration{Repository: model.Repository{StateDir: dir}}
	paths, err := StateRequiredPaths(t.Context(), reg, model.Job{})
	if err != nil || paths != nil {
		t.Fatalf("missing file must select all paths: %v %v", paths, err)
	}
	file := filepath.Join(dir, RequiredPathsFileName)
	os.WriteFile(file, []byte("# comment\n\nVendor/a.bin\n  Assets/b.png  \n"), 0o600)
	paths, err = StateRequiredPaths(t.Context(), reg, model.Job{})
	if err != nil || !reflect.DeepEqual(paths, []string{"Vendor/a.bin", "Assets/b.png"}) {
		t.Fatalf("paths %v %v", paths, err)
	}
	os.WriteFile(file, []byte("# none\n"), 0o600)
	if paths, err = StateRequiredPaths(t.Context(), reg, model.Job{}); err != nil || paths == nil || len(paths) != 0 {
		t.Fatalf("empty list must skip: %#v %v", paths, err)
	}
	os.WriteFile(file, []byte("../escape\n"), 0o600)
	if _, err = StateRequiredPaths(t.Context(), reg, model.Job{}); err == nil {
		t.Fatal("escaping path accepted")
	}
}

func TestBarrierCheckpoint(t *testing.T) {
	dir := t.TempDir()
	hook := BarrierCheckpoint(dir)
	hook(t.Context(), "job", CheckpointStaged) // No hold file: returns at once.
	os.WriteFile(filepath.Join(dir, "hold-staged"), nil, 0o600)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { hook(ctx, "job", CheckpointStaged); close(done) }()
	for {
		if _, err := os.Stat(filepath.Join(dir, "reached-staged-job")); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("barrier did not hold")
	case <-time.After(30 * time.Millisecond):
	}
	cancel()
	<-done
}
