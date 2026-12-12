package runner

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"xcodequeue/internal/checkout"
	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Force the runner's fallback verification of the idle checkout.
type busyPoolCheckout struct{ *checkout.Git }

func (busyPoolCheckout) Preflight(context.Context, model.Builder, string) (model.SavedCheckout, error) {
	return model.SavedCheckout{}, ports.ErrBuilderBusy
}

func heldPreflightSlot(t *testing.T, h *harness) (*worker, func()) {
	t.Helper()
	w := &worker{r: h.r, store: h.store, reg: h.reg, stateDir: h.dir, slot: 1}
	for i := range model.PoolSize {
		b := h.reg.PoolBuilder(i)
		ctx, release, err := checkoutlock.Acquire(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		// Only the checkout locks will be touched in this fixture.
		w.identities[i] = model.WorktreeIdentity{
			GitDir: filepath.Join(b.Path, ".git"), Lock: checkoutlock.Identity(ctx, b),
			Root: model.FileIdentity{Inode: uint64(i + 1)}, Admin: model.FileIdentity{Inode: uint64(i + 3)},
		}
		release()
	}
	lease := model.MaintenanceLease{Token: "setup", PoolSetupLock: w.identities[1].Lock}
	releaseSetup, err := h.store.AcquirePoolSetup(t.Context(), h.reg, lease, "")
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSetup()
	if err := h.store.EnablePool(t.Context(), h.reg, lease.Token, w.identities, ""); err != nil {
		t.Fatal(err)
	}
	_, release, err := checkoutlock.Acquire(t.Context(), w.builder())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return w, release
}

func TestPoolCancellationDuringPreflight(t *testing.T) {
	for _, tc := range []struct {
		name     string
		claimed  bool
		snapshot bool
		fallback bool
		latePoll bool
		release  bool
	}{
		{name: "before first check", claimed: true},
		{name: "head"},
		{name: "snapshot", snapshot: true},
		{name: "idle recheck", fallback: true},
		{name: "cancellation observed after lock timeout", latePoll: true},
		{name: "owner exits during cancellation", release: true},
		{name: "owner exits during idle recheck cancellation", fallback: true, release: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				w, release := heldPreflightSlot(t, h)
				if tc.latePoll {
					h.r.opts.CancelPollInterval = time.Second
				}
				if tc.claimed {
					h.r.opts.Checkpoint = func(ctx context.Context, _ string, cp Checkpoint) {
						if cp == CheckpointClaimed {
							<-ctx.Done()
						}
					}
				}
				h.r.deps.Checkout = checkout.New()
				if tc.fallback {
					h.r.deps.Checkout = busyPoolCheckout{checkout.New()}
				}
				h.enqueue("job-1", func(req *model.JobRequest) {
					req.Isolated = true
					if tc.snapshot {
						req.SourceMode = model.SourceSnapshot
						req.Source.Worktree = t.TempDir()
					}
				})
				job, token, err := w.claim(t.Context())
				if err != nil || job == nil {
					t.Fatalf("claim: %v, %v", job, err)
				}
				done := make(chan error, 1)
				go func() {
					_, err := w.runJob(t.Context(), token, *job)
					done <- err
				}()
				// Freeze the job at the claim barrier or in the flock retry.
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("preflight returned before cancellation: %v", err)
				default:
				}
				canceledAt := time.Now()
				if _, err := h.store.Cancel(t.Context(), job.ID, canceledAt); err != nil {
					t.Fatal(err)
				}
				if tc.latePoll {
					// The owner exits after the 250 ms timeout. A completed
					// lock failure must still hold the pool for recovery.
					time.AfterFunc(350*time.Millisecond, release)
				}
				if tc.release {
					// Let the poller cancel preflight, keeping the lock held
					// until the fresh check has started.
					time.Sleep(2 * h.r.opts.CancelPollInterval)
					synctest.Wait()
					if h.snapshot().Slots[0].Active == nil {
						t.Fatal("cancellation released the slot before checking Git")
					}
					release()
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(canceledAt); elapsed >= time.Second {
					t.Fatalf("canceling a contended preflight took %s", elapsed)
				}
				if got := h.job(job.ID); got.Outcome != model.OutcomeCancelled || got.StartedAt != nil || h.repo.pinned(job.ID) {
					t.Fatalf("canceled job: %+v", got)
				}
				snap := h.snapshot()
				slot := snap.Slots[0]
				if tc.release {
					if snap.DispatchHeld() || !slot.CheckoutVerified || slot.Block != nil {
						t.Fatalf("quiescent slot was quarantined: %+v", slot)
					}
				} else if !snap.DispatchHeld() || slot.CheckoutVerified || slot.Block == nil ||
					slot.Block.Diagnostic.Code != "checkout_activity_unverified" {
					t.Fatalf("unverified slot did not hold dispatch: %+v", slot)
				}
			})
		})
	}
}
