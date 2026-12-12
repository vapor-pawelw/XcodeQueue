package cleanup

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"xcodequeue/internal/model"
)

// Exercise the real maintenance transaction with fixture checkout identities.
// The composed CLI tests perform actual checkout verification.
func poolFixture(t *testing.T) fixture {
	t.Helper()
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	var identities [model.PoolSize]model.WorktreeIdentity
	for i := range identities {
		id := model.FileIdentity{Device: 1, Inode: uint64(i + 1)}
		identities[i] = model.WorktreeIdentity{
			GitDir: filepath.Join(f.reg.Repository.GitCommonDir, "worktrees", model.SlotID(i)),
			Admin:  id, Root: id, Lock: id,
		}
	}
	lease := model.MaintenanceLease{Token: "setup", PoolSetupLock: identities[1].Lock}
	requireOK(t, f.s.AcquirePoolSetup(t.Context(), lease))
	requireOK(t, f.s.EnablePool(t.Context(), f.reg, lease.Token, identities))
	return f
}

func TestConcurrentSlotRegistrationPreservesCustomInventory(t *testing.T) {
	f := poolFixture(t)
	inventory := filepath.Join(f.reg.Repository.StateDir, manifestName)
	const custom = `{"schema_version":1,"outputs":[{"name":"slot-2","kind":"derived_data"},{"name":"custom","kind":"artifact"}]}`
	writeFile(t, inventory, custom)
	done := make(chan error, model.PoolSize)
	for i := range model.PoolSize {
		go func() { done <- PrepareSlotOutput(f.reg, i) }()
	}
	for range model.PoolSize {
		requireOK(t, <-done)
	}
	writeFile(t, f.output("slot-1", "DerivedData", "one"), "one")
	writeFile(t, f.output("slot-2", "DerivedData", "two"), "two")
	writeFile(t, f.output("custom"), "custom")
	outside := f.output("unregistered", "keep")
	writeFile(t, outside, "cache")
	requireOK(t, os.Symlink(filepath.Dir(outside), f.output("slot-1", "cache-link")))

	preview, err := Clean(t.Context(), f.reg, f.s, nil, false)
	requireOK(t, err)
	want := []Entry{
		{f.output("custom"), 6, "artifact"},
		{f.output("slot-1"), 3, "output_directory"},
		{f.output("slot-2"), 3, "derived_data"},
	}
	if !reflect.DeepEqual(preview.Entries, want) || preview.EstimatedBytes != 12 {
		t.Fatalf("merged inventory: %+v", preview)
	}
	report, err := clean(t.Context(), f.reg, f.s, testOwner, nil, true, preview.PreviewToken)
	requireOK(t, err)
	if !report.Applied || len(report.Failures) != 0 || !reflect.DeepEqual(report.Entries, want) {
		t.Fatalf("apply: %+v", report)
	}
	for _, entry := range want {
		if _, err := os.Lstat(entry.Path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("output not removed: %q, %v", entry.Path, err)
		}
	}
	for path, content := range map[string]string{inventory: custom, outside: "cache"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Fatalf("%q changed: %q, %v", path, data, err)
		}
	}
	requireOK(t, PrepareSlotOutput(f.reg, 0))
	writeFile(t, f.output("slot-1", "new"), "new")
	again, err := Clean(t.Context(), f.reg, f.s, nil, false)
	requireOK(t, err)
	if !reflect.DeepEqual(again.Entries, want[1:2]) || again.PreviewToken == preview.PreviewToken {
		t.Fatalf("new generation not registered: %+v", again)
	}
}

func TestNeverAdoptExistingOrReplacedSlot(t *testing.T) {
	f := poolFixture(t)
	writeFile(t, f.output("slot-1", "manual"), "keep")
	writeFile(t, f.output("slot-1", slotWitness), "") // A marker alone grants nothing.
	requireOK(t, PrepareSlotOutput(f.reg, 0))
	if _, err := os.Lstat(filepath.Join(f.reg.Repository.StateDir, receiptName("slot-1"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created receipt for pre-existing directory: %v", err)
	}
	requireOK(t, PrepareSlotOutput(f.reg, 1))
	writeFile(t, f.output("slot-2", "original"), "keep")
	token := f.previewToken(t)
	requireOK(t, os.Rename(f.output("slot-2"), f.output("moved")))
	writeFile(t, f.output("slot-2", "manual"), "keep")
	requireOK(t, os.Link(f.output("moved", slotWitness), f.output("slot-2", slotWitness)))
	requireOK(t, PrepareSlotOutput(f.reg, 1))
	if code, stdout, _ := command(t.Context(), f, "--apply", "--if-preview", token, "--json"); code != 1 || stdout != "" {
		t.Fatalf("stale slot preview accepted: %d %q", code, stdout)
	}
	report, err := Clean(t.Context(), f.reg, f.s, testOwner, true)
	requireOK(t, err)
	if len(report.Entries) != 0 || len(report.Failures) != 0 {
		t.Fatalf("claimed an existing or replacement slot: %+v", report)
	}
	for _, path := range []string{f.output("slot-1", "manual"), f.output("slot-2", "manual"), f.output("moved", "original")} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
			t.Fatalf("unowned %q changed: %q, %v", path, data, err)
		}
	}
}

func TestPartialSlotDeletionCanBePreviewedAndRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission fixture requires an unprivileged user")
	}
	f := poolFixture(t)
	requireOK(t, PrepareSlotOutput(f.reg, 0))
	writeFile(t, f.output("slot-1", "first"), "ok")
	blocked := f.output("slot-1", "unwritable")
	writeFile(t, filepath.Join(blocked, "marker"), "keep")
	requireOK(t, os.Chmod(blocked, 0500))
	t.Cleanup(func() { _ = os.Chmod(blocked, 0700) })
	apply := func(token string) *Report {
		t.Helper()
		report, err := clean(t.Context(), f.reg, f.s, testOwner, nil, true, token)
		requireOK(t, err)
		return report
	}
	first := apply(f.previewToken(t))
	if !first.Applied || len(first.Failures) != 1 || first.EstimatedBytes != 6 || f.snapshot(t).Maintenance != nil {
		t.Fatalf("partial apply: %+v", first)
	}
	requireOK(t, os.Chmod(blocked, 0700))
	again := apply(f.previewToken(t))
	if !again.Applied || len(again.Failures) != 0 || again.EstimatedBytes != 4 {
		t.Fatalf("retry: %+v", again)
	}
	if _, err := os.Lstat(f.output("slot-1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("slot remained after retry: %v", err)
	}
}

func TestMissingOrLinkedWitnessLeavesOutputsUnregistered(t *testing.T) {
	f := poolFixture(t)
	for i := range model.PoolSize {
		requireOK(t, PrepareSlotOutput(f.reg, i))
		slot := model.SlotID(i)
		writeFile(t, f.output(slot, "keep"), "keep")
		marker := f.output(slot, slotWitness)
		moved := f.output(slot + "-saved")
		requireOK(t, os.Rename(marker, moved))
		if i == 1 {
			requireOK(t, os.Symlink(moved, marker))
		}
		requireOK(t, PrepareSlotOutput(f.reg, i))
	}
	report, err := Clean(t.Context(), f.reg, f.s, testOwner, true)
	requireOK(t, err)
	if len(report.Entries) != 0 {
		t.Fatalf("adopted a slot with a missing or linked marker: %+v", report)
	}
	for i := range model.PoolSize {
		_, err := os.Stat(f.output(model.SlotID(i), "keep"))
		requireOK(t, err)
	}
}

func TestSlotRegistrationRejectsLinksAndUnknownReceipts(t *testing.T) {
	for _, path := range []string{outputRoot, filepath.Join(outputRoot, "slot-1"), receiptName("slot-1"), "manual receipt"} {
		t.Run(path, func(t *testing.T) {
			f := poolFixture(t)
			target := f.reg.Builder.Path
			name := filepath.Join(f.reg.Repository.StateDir, path)
			if path == "manual receipt" {
				name = filepath.Join(f.reg.Repository.StateDir, receiptName("slot-1"))
				writeFile(t, name, "keep")
			} else {
				requireOK(t, os.MkdirAll(filepath.Dir(name), 0700))
				requireOK(t, os.Symlink(target, name))
			}
			if err := PrepareSlotOutput(f.reg, 0); err == nil {
				t.Fatal("unsafe output registration succeeded")
			}
			if path == "manual receipt" {
				if got, err := os.ReadFile(name); err != nil || string(got) != "keep" {
					t.Fatalf("manual receipt overwritten: %q %v", got, err)
				}
			} else if got, err := os.Readlink(name); err != nil || got != target {
				t.Fatalf("link overwritten: %q %v", got, err)
			}
			for _, child := range []string{"slot-1", slotWitness} {
				if _, err := os.Lstat(filepath.Join(target, child)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("wrote through a link: %s %v", child, err)
				}
			}
		})
	}
}
