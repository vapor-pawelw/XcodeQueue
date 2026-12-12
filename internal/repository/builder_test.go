package repository

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestPrimaryBindingRejectsReplacedMetadata(t *testing.T) {
	for _, part := range []string{"admin", "common", "lock"} {
		t.Run(part, func(t *testing.T) {
			f := newFixture(t)
			repo := discover(t, f.service, f.task).Repository
			reg, err := f.service.Setup(t.Context(), repo, model.BuilderDedicated)
			if err != nil {
				t.Fatal(err)
			}
			snapshot := model.QueueSnapshot{Registration: reg, CheckoutVerified: true}
			builder, err := f.service.SingleBuilder(t.Context(), snapshot)
			if err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(repo.StateDir, registrationName)
			before := readFile(t, record)
			// Exchange just the directory inode, keeping the Git location,
			// child directories, HEAD, index, config and backlinks intact.
			path := map[string]string{"admin": builder.Identity.GitDir, "common": repo.GitCommonDir, "lock": builder.MutationLock}[part]
			saved := filepath.Join(f.base, "saved")
			if err := os.Rename(path, saved); err != nil {
				t.Fatal(err)
			}
			if part == "lock" {
				writeFile(t, path, "")
			} else {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				entries, err := os.ReadDir(saved)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if err := os.Rename(filepath.Join(saved, entry.Name()), filepath.Join(path, entry.Name())); err != nil {
						t.Fatal(err)
					}
				}
			}
			if read, err := f.service.ReadRegistration(t.Context(), repo); err != nil || read != reg {
				t.Fatalf("durable registration is unavailable for inspection: %+v, %v", read, err)
			}
			if _, err := f.service.Registration(t.Context(), repo); err == nil {
				t.Fatal("live registration accepted replacement")
			}
			if _, err := f.service.SingleBuilder(t.Context(), snapshot); err == nil {
				t.Fatal("worker startup accepted replacement")
			}
			if _, err := f.service.Setup(t.Context(), repo, model.BuilderDedicated); err == nil || !bytes.Equal(before, readFile(t, record)) {
				t.Fatal("setup adopted replacement")
			}
			// Recovery must use the recorded identity to verify the lease.
			snapshot.CheckoutVerified = false
			snapshot.Active = &model.ActiveLease{JobID: "interrupted"}
			if got, err := f.service.SingleBuilder(t.Context(), snapshot); err != nil || got != builder {
				t.Fatalf("lost recovery binding: %+v, %v", got, err)
			}
		})
	}
}

func TestSetupDoesNotRecreateLostMainRegistration(t *testing.T) {
	f := newFixture(t)
	repo := discover(t, f.service, f.task).Repository
	if _, err := f.service.Setup(t.Context(), repo, model.BuilderMain); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo.StateDir, registrationName)
	writeFile(t, filepath.Join(repo.StateDir, "state.json"), "{}")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Setup(t.Context(), repo, model.BuilderMain); !errors.Is(err, ports.ErrRegistrationConflict) {
		t.Fatalf("reinitialized a queue with missing registration: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup wrote a new identity for existing jobs: %v", err)
	}
}

func TestLegacyBindingRequiresUnambiguousIdleCheckout(t *testing.T) {
	f := newFixture(t)
	repo := discover(t, f.service, f.task).Repository
	reg, err := f.service.Setup(t.Context(), repo, model.BuilderDedicated)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRegistration(registrationRecord{Version: 1, Registration: reg}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(reg.PoolBuilder(0).MutationLock); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo.StateDir, registrationName)
	before := readFile(t, path)
	for _, snapshot := range []model.QueueSnapshot{
		{Registration: reg, Active: &model.ActiveLease{}},
		{Registration: reg, Block: &model.BuilderBlock{}},
		{Registration: reg, CheckoutVerified: true, Maintenance: &model.MaintenanceLease{}},
	} {
		if _, err := f.service.SingleBuilder(t.Context(), snapshot); !errors.Is(err, ports.ErrRecoveryUnsafe) {
			t.Fatalf("binding during an interrupted operation: %v", err)
		}
	}
	saved := filepath.Join(f.base, "original")
	runGit(t, f.main, "worktree", "move", reg.Builder.Path, saved)
	runGit(t, f.main, "worktree", "add", "--detach", reg.Builder.Path, "HEAD")
	snapshot := model.QueueSnapshot{Registration: reg, CheckoutVerified: true}
	if _, err := f.service.SingleBuilder(t.Context(), snapshot); !errors.Is(err, ports.ErrRegistrationConflict) {
		t.Fatalf("bound ambiguous legacy builder: %v", err)
	}
	if !bytes.Equal(readFile(t, path), before) {
		t.Fatal("failed upgrade changed registration")
	}
	runGit(t, f.main, "worktree", "move", reg.Builder.Path, filepath.Join(f.base, "other"))
	runGit(t, f.main, "worktree", "move", saved, reg.Builder.Path)
	if b, err := f.service.SingleBuilder(t.Context(), snapshot); err != nil || b.Identity.Root.Inode == 0 || bytes.Equal(readFile(t, path), before) {
		t.Fatalf("failed to bind restored legacy worktree: %+v, %v", b, err)
	}
}
