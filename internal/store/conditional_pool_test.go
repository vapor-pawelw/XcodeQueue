package store

import (
	"bytes"
	"errors"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func poolSetupLease() model.MaintenanceLease {
	return model.MaintenanceLease{
		Token: "pool-setup", Owner: model.ProcessIdentity{PID: 77, GroupID: 77, StartID: "start"},
		PoolSetupLock: model.FileIdentity{Device: 1, Inode: 2},
	}
}

func TestConditionalPoolFirstWriteReservesMaintenance(t *testing.T) {
	s := newStoreAt(t, t.TempDir())
	reg := registration(s.Dir(), model.BuilderDedicated)
	lease := poolSetupLease()
	release, err := s.AcquirePoolSetup(t.Context(), reg, lease, ports.PoolIfUnregistered)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	st, err := s.readState()
	if err != nil || st.revision != 1 || st.snap.Maintenance == nil || *st.snap.Maintenance != lease || st.snap.Paused {
		t.Fatalf("first revision lacks pool setup reservation: %+v, %v", st, err)
	}
	if err := s.EndMaintenance(t.Context(), lease.Token, verified()); err != nil {
		t.Fatal(err)
	}
	// The same registration and an empty queue are still an existing owner.
	before := readFile(t, s.StatePath())
	for _, condition := range []ports.PoolCondition{ports.PoolIfUnregistered, ports.PoolIfPausedSingle} {
		if release, err := s.AcquirePoolSetup(t.Context(), reg, lease, condition); err == nil {
			release()
			t.Fatalf("%s accepted an existing unpaused single", condition)
		}
	}
	if !bytes.Equal(before, readFile(t, s.StatePath())) {
		t.Fatal("refusal wrote queue state")
	}
}

func TestConditionalPoolResumeRacesReservation(t *testing.T) {
	ctx := t.Context()
	s := newStore(t, model.BuilderDedicated)
	other := newStoreAt(t, s.Dir())
	reg := mustSnapshot(t, s).Registration
	lease := poolSetupLease()
	for range 10 {
		if _, err := s.Pause(ctx, false, at(0)); err != nil {
			t.Fatal(err)
		}
		resumed := make(chan error, 1)
		go func() { resumed <- other.Resume(ctx) }()
		release, setupErr := s.AcquirePoolSetup(ctx, reg, lease, ports.PoolIfPausedSingle)
		resumeErr := <-resumed
		snap := mustSnapshot(t, s)
		if setupErr == nil {
			release()
			if !errors.Is(resumeErr, ports.ErrMaintenanceDenied) || !snap.Paused || snap.Maintenance == nil {
				t.Fatalf("resume bypassed reservation: %+v, %v", snap, resumeErr)
			}
			// A crashed setup loses its process guard. The durable lease
			// still holds dispatch while resume starts ordinary recovery.
			if err := other.Resume(ctx); err != nil || !mustSnapshot(t, s).DispatchHeld() {
				t.Fatalf("interrupted setup lost recovery behavior: %v", err)
			}
			if err := s.EndMaintenance(ctx, lease.Token, verified()); err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(setupErr, ports.ErrMaintenanceDenied) || resumeErr != nil || snap.Paused || snap.Maintenance != nil {
			t.Fatalf("setup bypassed resume: %+v, setup=%v, resume=%v", snap, setupErr, resumeErr)
		}
	}
}

func TestConditionalPoolRechecksPauseAtPromotion(t *testing.T) {
	ctx := t.Context()
	s := newStore(t, model.BuilderDedicated)
	reg := mustSnapshot(t, s).Registration
	if _, err := s.Pause(ctx, false, at(0)); err != nil {
		t.Fatal(err)
	}
	lease := poolSetupLease()
	release, err := s.AcquirePoolSetup(ctx, reg, lease, ports.PoolIfPausedSingle)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// Simulate a pre-guard client clearing pause while Git is running.
	if err := s.mutate(ctx, "legacy resume", false, func(st *state) (*state, bool, error) {
		st.snap.Paused = false
		return st, true, nil
	}); err != nil {
		t.Fatal(err)
	}
	var identities [model.PoolSize]model.WorktreeIdentity
	identities[1].Lock = lease.PoolSetupLock
	before := readFile(t, s.StatePath())
	wantErr(t, s.EnablePool(ctx, reg, lease.Token, identities, ports.PoolIfPausedSingle), ports.ErrMaintenanceDenied)
	if !bytes.Equal(before, readFile(t, s.StatePath())) {
		t.Fatal("promotion changed a resumed queue")
	}
}
