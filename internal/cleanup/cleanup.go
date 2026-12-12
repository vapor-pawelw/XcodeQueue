// Package cleanup plans and applies cleanup for registered dedicated builders.
package cleanup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Store is the subset of ports.Store used by cleanup.
type Store interface {
	Snapshot(context.Context) (model.QueueSnapshot, error)
	AcquireMaintenance(context.Context, model.MaintenanceLease) error
	EndMaintenance(context.Context, string, ports.SafetyResult) error
}

// IdentityLookup is satisfied by the process supervisor's LookupIdentity method.
type IdentityLookup func(context.Context, int) (model.ProcessIdentity, error)

// SlotVerifier checks a pool checkout without taking a mutation lock.
// Apply owns all the checkout locks before calling it.
type SlotVerifier func(context.Context, model.Registration, int) error

type Report struct {
	SchemaVersion  int       `json:"schema_version"`
	Applied        bool      `json:"applied"`
	EstimatedBytes int64     `json:"estimated_bytes"`
	Entries        []Entry   `json:"entries"`
	Failures       []Failure `json:"failures"`
	PreviewToken   string    `json:"preview_token,omitempty"`
}

type Entry struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
	Kind  string `json:"kind"`
}

type Failure struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// Clean accepts the registration verified by XQ-02 and the corresponding store.
// Preview only reads state and files. Apply takes exclusive ownership before
// reading the inventory or inspecting any output. A nil report is a refusal.
// A non-nil report can have path failures and a separate lease release error.
func Clean(ctx context.Context, reg model.Registration, store Store, lookup IdentityLookup, apply bool) (*Report, error) {
	return clean(ctx, reg, store, lookup, nil, apply, "")
}

func clean(ctx context.Context, reg model.Registration, store Store, lookup IdentityLookup, verify SlotVerifier, apply bool, ifPreview string) (report *Report, err error) {
	if reg.Builder.Mode != model.BuilderDedicated {
		return nil, denied("cleanup requires a dedicated builder")
	}
	snapshot, err := store.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if snapshot.Registration != reg {
		return nil, fmt.Errorf("%w: queue state and builder registration differ; inspect xq doctor", ports.ErrRegistrationConflict)
	}
	if err := checkReady(snapshot); err != nil {
		return nil, err
	}
	if apply {
		lease, err := newLease(ctx, lookup)
		if err != nil {
			return nil, err
		}
		if err := store.AcquireMaintenance(ctx, lease); err != nil {
			if errors.Is(err, ports.ErrCommitUncertain) {
				// An uncertain acquisition never authorizes deletion. Undo it
				// if it became visible, ignoring an absent token.
				undoErr := endMaintenance(ctx, store, lease.Token)
				if errors.Is(undoErr, ports.ErrLeaseConflict) {
					undoErr = nil
				}
				err = errors.Join(err, undoErr)
			}
			return nil, err
		}
		defer func() {
			err = errors.Join(err, endMaintenance(ctx, store, lease.Token))
		}()
		// Read again under the maintenance lease. Setup may have
		// added a slot after our initial snapshot but before acquisition.
		snapshot, err = store.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		if snapshot.Registration != reg || snapshot.Maintenance == nil || *snapshot.Maintenance != lease {
			return nil, denied("registration or cleanup lease changed; inspect xq doctor")
		}
	}

	bindings, err := captureCheckouts(snapshot)
	if err != nil {
		return nil, denied(fmt.Sprintf("verify builder identity: %v", err))
	}
	if apply {
		// Diagnostics deliberately avoid flock. Maintenance must instead
		// exclude surviving Git owners through inspection and deletion.
		for i := range snapshot.BuilderSlots() {
			builder := reg.PoolBuilder(i)
			builder.Identity = bindings.Builders[i]
			if builder.Identity.Lock.Inode == 0 {
				continue // Unbound legacy single builder.
			}
			_, release, err := checkoutlock.Acquire(ctx, builder)
			if err != nil {
				return nil, denied(fmt.Sprintf("verify %s is idle: %v", model.SlotID(i), err))
			}
			defer release()
		}
	}
	if verify != nil {
		for i := range snapshot.Slots {
			if err := verify(ctx, reg, i); err != nil {
				return nil, denied(fmt.Sprintf("%s could not be verified: %v", model.SlotID(i), err))
			}
		}
	}
	return cleanOutputs(ctx, snapshot, bindings, apply, ifPreview)
}

func checkReady(snapshot model.QueueSnapshot) error {
	if !snapshot.Paused {
		return denied("pause the queue with xq pause")
	}
	if snapshot.Maintenance != nil {
		return denied("another maintenance operation holds the builder; inspect xq doctor if it has stopped")
	}
	for i, slot := range snapshot.BuilderSlots() {
		subject := "the builder"
		if len(snapshot.Slots) != 0 {
			subject = model.SlotID(i)
		}
		switch {
		case slot.Block != nil:
			return denied(subject + " is blocked; inspect xq doctor: " + slot.Block.Diagnostic.Message)
		case slot.Active != nil:
			for _, job := range snapshot.Jobs {
				if job.ID == slot.Active.JobID {
					return denied("wait for active job " + model.JobReference(job.Sequence) + " to release " + subject)
				}
			}
			return denied("wait for the active job to release " + subject + ". Check xq status")
		case !slot.CheckoutVerified:
			return denied(subject + " checkout is unverified; inspect xq doctor")
		}
	}
	return nil
}

func denied(reason string) error {
	return fmt.Errorf("%w: %s", ports.ErrMaintenanceDenied, reason)
}

func newLease(ctx context.Context, lookup IdentityLookup) (model.MaintenanceLease, error) {
	if lookup == nil {
		return model.MaintenanceLease{}, errors.New("cleanup apply requires a process identity provider")
	}
	pid := os.Getpid()
	owner, err := lookup(ctx, pid)
	if err != nil {
		return model.MaintenanceLease{}, fmt.Errorf("identify cleanup process %d: %w", pid, err)
	}
	if owner.PID != pid || owner.GroupID <= 0 || owner.StartID == "" {
		return model.MaintenanceLease{}, fmt.Errorf("incomplete cleanup process identity for PID %d", pid)
	}
	var token [16]byte
	rand.Read(token[:])
	return model.MaintenanceLease{Token: hex.EncodeToString(token[:]), Owner: owner}, nil
}

func endMaintenance(ctx context.Context, store Store, token string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	safe := ports.SafetyResult{CheckoutVerified: true}
	err := store.EndMaintenance(ctx, token, safe)
	if errors.Is(err, ports.ErrCommitUncertain) {
		snapshot, readErr := store.Snapshot(ctx)
		switch {
		case readErr != nil:
			err = errors.Join(err, readErr)
		case snapshot.Maintenance == nil || snapshot.Maintenance.Token != token:
			return nil
		default:
			err = store.EndMaintenance(ctx, token, safe)
		}
	}
	if err != nil {
		return fmt.Errorf("release cleanup maintenance lease; inspect xq doctor: %w", err)
	}
	return nil
}
