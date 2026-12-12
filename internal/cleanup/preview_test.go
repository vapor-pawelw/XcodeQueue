package cleanup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func (f fixture) previewToken(t *testing.T) string {
	t.Helper()
	report, err := Clean(t.Context(), f.reg, f.s, nil, false)
	requireOK(t, err)
	if report.Applied || report.PreviewToken == "" {
		t.Fatalf("invalid preview: %+v", report)
	}
	return report.PreviewToken
}

func TestGuardReplansAfterTakingLease(t *testing.T) {
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	f.inventory(t, output{"first", "artifact"})
	writeFile(t, f.output("first"), "ok")
	writeFile(t, f.output("second"), "ok")
	token := f.previewToken(t)
	if token != f.previewToken(t) {
		t.Fatal("an unchanged preview produced a different token")
	}
	hooks := leaseHooks{Store: f.s, acquire: func(ctx context.Context, lease model.MaintenanceLease) error {
		requireOK(t, f.s.AcquireMaintenance(ctx, lease))
		f.inventory(t, output{"first", "artifact"}, output{"second", "artifact"})
		return nil
	}}
	report, err := clean(t.Context(), f.reg, hooks, testOwner, nil, true, token)
	if !errors.Is(err, ports.ErrMaintenanceDenied) || report != nil || f.snapshot(t).Maintenance != nil {
		t.Fatalf("changed inventory under lease: %+v, %v", report, err)
	}
	for _, path := range []string{"first", "second"} {
		if got, err := os.ReadFile(f.output(path)); err != nil || string(got) != "ok" {
			t.Fatalf("%s changed on stale apply: %q, %v", path, got, err)
		}
	}
}

func TestGuardRevalidatesInventoryAndOpenedRootAfterScan(t *testing.T) {
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	f.inventory(t, output{"first", "artifact"})
	writeFile(t, f.output("first"), "ok")
	snapshot := f.snapshot(t)
	state, err := openState(f.reg)
	requireOK(t, err)
	defer state.Close()
	root, err := openDirectory(state, outputRoot)
	requireOK(t, err)
	defer root.Close()
	outputs, err := registeredOutputs(state, snapshot)
	requireOK(t, err)
	requireOK(t, verifyPlan(state, root, snapshot, outputs, nil))
	f.inventory(t, output{"added", "artifact"})
	if err := verifyPlan(state, root, snapshot, outputs, nil); err == nil {
		t.Fatal("late inventory change was ignored")
	}
	f.inventory(t, output{"first", "artifact"})
	requireOK(t, os.Rename(f.output(), f.output()+"-moved"))
	writeFile(t, f.output("first"), "ok")
	if err := verifyPlan(state, root, snapshot, outputs, nil); err == nil {
		t.Fatal("open root no longer at the previewed path was accepted")
	}
}

func TestGuardRefusesEntireChangedPlan(t *testing.T) {
	for _, change := range []string{
		"missing registration added", "kind changed", "output appeared", "output removed",
		"new inode", "nested rename", "nested replacement", "unsafe symlink", "nested git",
	} {
		t.Run(change, func(t *testing.T) {
			f := setup(t, model.BuilderDedicated)
			f.pause(t)
			safe := output{"first", "artifact"}
			dir := output{"last", "derived_data"}
			missing := output{"absent", "artifact"}
			f.inventory(t, safe, dir, missing)
			writeFile(t, f.output("first"), "original")
			last := f.output("last")
			child := filepath.Join(last, "marker")
			writeFile(t, child, "same")
			info, err := os.Stat(last)
			requireOK(t, err)
			token := f.previewToken(t)
			switch change {
			case "missing registration added":
				f.inventory(t, safe, dir, missing, output{"absent2", "artifact"})
			case "kind changed":
				f.inventory(t, safe, output{"last", "output_directory"}, missing)
			case "output appeared":
				writeFile(t, f.output("absent"), "new")
			case "output removed":
				requireOK(t, os.Rename(last, f.output("moved")))
			case "new inode":
				requireOK(t, os.Rename(last, f.output("moved")))
				requireOK(t, os.Mkdir(last, 0700))
				requireOK(t, os.Rename(f.output("moved", "marker"), child))
				requireOK(t, os.Chtimes(last, info.ModTime(), info.ModTime()))
			case "nested rename":
				requireOK(t, os.Rename(child, filepath.Join(last, "renamed")))
				requireOK(t, os.Chtimes(last, info.ModTime(), info.ModTime()))
			case "nested replacement":
				old, err := os.Stat(child)
				requireOK(t, err)
				requireOK(t, os.Rename(child, f.output("moved")))
				writeFile(t, child, "same")
				requireOK(t, os.Chtimes(child, old.ModTime(), old.ModTime()))
				requireOK(t, os.Chtimes(last, info.ModTime(), info.ModTime()))
			case "unsafe symlink":
				requireOK(t, os.Rename(last, f.output("moved")))
				requireOK(t, os.Symlink(f.reg.Builder.Path, last))
			case "nested git":
				writeFile(t, filepath.Join(last, ".GiT", "HEAD"), "keep")
			}
			code, stdout, stderr := command(t.Context(), f, "--apply", "--if-preview", token, "--json")
			if code != 1 || stdout != "" || stderr == "" || f.snapshot(t).Maintenance != nil {
				t.Fatalf("expected refusal with released lease: %d %q %q", code, stdout, stderr)
			}
			if data, err := os.ReadFile(f.output("first")); err != nil || string(data) != "original" {
				t.Fatalf("first entry removed before refusal: %q, %v", data, err)
			}
		})
	}
}

func TestPreviewGuardArgumentErrorsNeverFallBackToApply(t *testing.T) {
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	f.inventory(t, output{"file", "artifact"})
	writeFile(t, f.output("file"), "safe")
	token := f.previewToken(t)
	for _, args := range [][]string{
		{"--if-preview", token}, {"--apply", "--if-preview"}, {"--apply", "--if-preview", ""},
		{"--apply", "--if-preview", "--json"}, {"--apply", "--if-preview", token, "--if-preview", token},
	} {
		code, stdout, stderr := command(t.Context(), f, args...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, "--if-preview") {
			t.Fatalf("%v: %d %q %q", args, code, stdout, stderr)
		}
	}
	if data, err := os.ReadFile(f.output("file")); err != nil || string(data) != "safe" {
		t.Fatalf("unexpected deletion: %q, %v", data, err)
	}
}
