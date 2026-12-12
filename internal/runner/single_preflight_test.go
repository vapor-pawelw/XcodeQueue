package runner

import (
	"testing"
	"testing/synctest"
	"time"

	"xcodequeue/internal/checkout"
	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
)

func TestSingleBuilderCancellationDuringLockWait(t *testing.T) {
	for _, tc := range []struct {
		name      string
		releaseAt time.Duration
		blocked   bool
	}{
		{"owner exits during cancellation", 10 * time.Millisecond, false},
		{"owner still holds the lock", time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				h.r.deps.Checkout = checkout.New()
				b := h.reg.PoolBuilder(0)
				lock, release, err := checkoutlock.Acquire(t.Context(), b)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				b.Identity.Lock = checkoutlock.Identity(lock, b)
				w := &worker{r: h.r, store: h.store, stateDir: h.dir, reg: h.reg, single: b}
				h.enqueue("job-1")
				job, token, err := w.claim(t.Context())
				if err != nil || job == nil {
					t.Fatalf("claim: %v, %v", job, err)
				}
				done := make(chan error, 1)
				go func() {
					_, err := w.runJob(t.Context(), token, *job)
					done <- err
				}()
				synctest.Wait()
				if _, err := h.store.Pause(t.Context(), true, time.Now()); err != nil {
					t.Fatal(err)
				}
				// The cancellation poll interrupts the first lock wait at 5 ms.
				// Only the fresh check can observe the owner's subsequent exit.
				time.AfterFunc(tc.releaseAt, release)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				snap := h.snapshot()
				if got := h.job(job.ID); got.Outcome != model.OutcomeCancelled || got.StartedAt != nil ||
					snap.CheckoutVerified == tc.blocked || (snap.Block != nil) != tc.blocked || h.repo.pinned(job.ID) != tc.blocked {
					t.Fatalf("cancelled job %s, verified=%t block=%+v pinned=%t", got.Outcome, snap.CheckoutVerified, snap.Block, h.repo.pinned(job.ID))
				}
			})
		})
	}
}
