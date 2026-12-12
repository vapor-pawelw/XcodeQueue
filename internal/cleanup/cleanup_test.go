package cleanup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/repository"
	"xcodequeue/internal/store"
)

type fixture struct {
	reg model.Registration
	s   *store.Store
}

func setup(t *testing.T, mode model.BuilderMode) fixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	main := filepath.Join(root, "main")
	requireOK(t, os.Mkdir(main, 0700))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = main
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	git("init", "--quiet")
	writeFile(t, filepath.Join(main, "source"), "committed")
	git("add", "source")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "fixture")
	r, err := repository.New(filepath.Join(root, "state"), filepath.Join(root, "builders"))
	requireOK(t, err)
	loc, err := r.Discover(ctx, main)
	requireOK(t, err)
	_, err = r.Setup(ctx, loc.Repository, mode)
	requireOK(t, err)
	reg, err := r.Registration(ctx, loc.Repository)
	requireOK(t, err)
	s, err := store.New(loc.Repository.StateDir)
	requireOK(t, err)
	requireOK(t, s.Initialize(ctx, reg))
	return fixture{reg, s}
}

func (f fixture) pause(t *testing.T) {
	t.Helper()
	_, err := f.s.Pause(context.Background(), false, time.Now())
	requireOK(t, err)
}

func (f fixture) snapshot(t *testing.T) model.QueueSnapshot {
	t.Helper()
	snapshot, err := f.s.Snapshot(context.Background())
	requireOK(t, err)
	return snapshot
}

func (f fixture) output(parts ...string) string {
	return filepath.Join(append([]string{f.reg.Repository.StateDir, outputRoot}, parts...)...)
}

func (f fixture) inventory(t *testing.T, outputs ...output) {
	t.Helper()
	data, err := json.Marshal(manifest{1, outputs})
	requireOK(t, err)
	writeFile(t, filepath.Join(f.reg.Repository.StateDir, manifestName), string(data))
}

func (f fixture) admission(t *testing.T) {
	t.Helper()
	_, err := f.s.Enqueue(context.Background(), "job-01", model.JobRequest{
		Source: model.Source{
			Worktree: f.reg.Repository.MainWorktree, WorkingDir: ".",
			Commit: strings.Repeat("a", 40), Branch: "main",
		},
		Argv: []string{"xcodebuild"},
	}, time.Now())
	requireOK(t, err)
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	requireOK(t, os.MkdirAll(filepath.Dir(path), 0700))
	requireOK(t, os.WriteFile(path, []byte(content), 0600))
}

func testOwner(_ context.Context, pid int) (model.ProcessIdentity, error) {
	return model.ProcessIdentity{PID: pid, GroupID: pid, StartID: "test-owner"}, nil
}

func command(ctx context.Context, f fixture, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := Run(ctx, args, f.reg, f.s, testOwner, nil, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestPreviewApplyAndPreserve(t *testing.T) {
	ctx := context.Background()
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	f.admission(t)
	_, err := f.s.Cancel(ctx, "job-01", time.Now())
	requireOK(t, err)
	f.inventory(t, output{"DerivedData", "derived_data"}, output{"artifact", "artifact"}, output{"absent", "output_directory"})
	writeFile(t, f.output("DerivedData", "result"), "1234567")
	writeFile(t, f.output("artifact"), "abc")
	preserved := []string{
		filepath.Join(f.reg.Builder.Path, "untracked"),
		filepath.Join(f.reg.Builder.Path, "DerivedData", "user-owned"),
		filepath.Join(f.reg.Repository.StateDir, "logs", "job-01.log"),
		filepath.Join(f.reg.Repository.GitCommonDir, "lfs", "objects", "fixture"),
		filepath.Join(filepath.Dir(f.reg.Repository.MainWorktree), "bazel-cache", "shared"),
		f.output("unknown", "user-owned"),
	}
	for _, path := range preserved {
		writeFile(t, path, "retain")
	}
	requireOK(t, os.Symlink(filepath.Dir(preserved[4]), f.output("DerivedData", "bazel-link")))
	original := f.snapshot(t)
	for _, apply := range []bool{false, true} {
		args := []string{"--json"}
		if apply {
			args = append(args, "--apply")
		}
		code, stdout, stderr := command(ctx, f, args...)
		if code != 0 || stderr != "" {
			t.Fatalf("apply=%t: exit %d: %s", apply, code, stderr)
		}
		var report Report
		requireOK(t, json.Unmarshal([]byte(stdout), &report))
		expected := Report{SchemaVersion: 1, Applied: apply, EstimatedBytes: 10, Entries: []Entry{
			{f.output("DerivedData"), 7, "derived_data"},
			{f.output("artifact"), 3, "artifact"},
		}, Failures: []Failure{}}
		if !apply {
			if report.PreviewToken == "" {
				t.Fatal("preview has no token")
			}
			expected.PreviewToken = report.PreviewToken
		}
		if !reflect.DeepEqual(report, expected) {
			t.Fatalf("report = %+v, want %+v", report, expected)
		}
		for _, path := range []string{f.output("DerivedData"), f.output("artifact")} {
			_, err := os.Lstat(path)
			if (apply && !errors.Is(err, os.ErrNotExist)) || (!apply && err != nil) {
				t.Fatalf("apply=%t, stat %q: %v", apply, path, err)
			}
		}
		for _, path := range preserved {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "retain" {
				t.Fatalf("preserved %q = %q, %v", path, data, err)
			}
		}
		for _, path := range []string{f.reg.Builder.Path, f.reg.Repository.MainWorktree} {
			data, err := os.ReadFile(filepath.Join(path, "source"))
			if err != nil || string(data) != "committed" {
				t.Fatalf("checkout at %q: %q, %v", path, data, err)
			}
		}
		if got := f.snapshot(t); !reflect.DeepEqual(got, original) {
			t.Fatalf("queue changed: %+v", got)
		}
	}
	code, stdout, stderr := command(ctx, f, "--apply", "--json")
	if code != 0 || stderr != "" || stdout != "{\"schema_version\":1,\"applied\":true,\"estimated_bytes\":0,\"entries\":[],\"failures\":[]}\n" {
		t.Fatalf("repeat apply: %d %q %q", code, stdout, stderr)
	}
}

func TestReadinessRefusals(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, diagnostic string
		mode             model.BuilderMode
		prepare          func(*testing.T, fixture)
	}{
		{"main", "dedicated", model.BuilderMain, nil},
		{"running queue", "xq pause", model.BuilderDedicated, nil},
		{"active paused", "active job job-1 to release", model.BuilderDedicated, func(t *testing.T, f fixture) {
			f.admission(t)
			_, err := f.s.Claim(ctx, "job-token", time.Now())
			requireOK(t, err)
			f.pause(t)
		}},
		{"maintenance", "maintenance operation", model.BuilderDedicated, func(t *testing.T, f fixture) {
			f.pause(t)
			requireOK(t, f.s.AcquireMaintenance(ctx, model.MaintenanceLease{Token: "another"}))
		}},
		{"blocked", "restore failed", model.BuilderDedicated, func(t *testing.T, f fixture) {
			f.pause(t)
			requireOK(t, f.s.AcquireMaintenance(ctx, model.MaintenanceLease{Token: "another"}))
			requireOK(t, f.s.EndMaintenance(ctx, "another", ports.SafetyResult{
				BlockReason: &model.Diagnostic{Code: "unsafe", Message: "restore failed"},
			}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, tc.mode)
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			f.inventory(t, output{"artifact", "artifact"})
			writeFile(t, f.output("artifact"), "keep")
			for _, args := range [][]string{{"--json"}, {"--apply", "--json"}} {
				code, stdout, stderr := command(ctx, f, args...)
				if code == 0 || stdout != "" || !strings.Contains(stderr, tc.diagnostic) {
					t.Fatalf("%v: %d %q %q", args, code, stdout, stderr)
				}
				_, err := os.Stat(f.output("artifact"))
				requireOK(t, err)
			}
		})
	}
}

func TestPathRefusalsAndPartialReport(t *testing.T) {
	ctx := context.Background()
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	writeFile(t, f.output("safe"), "safe")
	writeFile(t, filepath.Join(f.reg.Builder.Path, "keep"), "checkout")
	requireOK(t, os.Symlink(f.reg.Builder.Path, f.output("escape")))
	f.inventory(t, output{"escape", "output_directory"})
	for _, args := range [][]string{{"--json"}, {"--apply", "--json"}} {
		code, stdout, stderr := command(ctx, f, args...)
		if code == 0 || stdout != "" || !strings.Contains(stderr, f.output("escape")) {
			t.Fatalf("%v: %d %q %q", args, code, stdout, stderr)
		}
	}
	f.inventory(t, output{"escape", "output_directory"}, output{"safe", "artifact"})
	code, stdout, stderr := command(ctx, f, "--apply", "--json")
	if code != 1 || !strings.Contains(stderr, f.output("escape")) {
		t.Fatalf("partial apply: %d %q %q", code, stdout, stderr)
	}
	var report Report
	requireOK(t, json.Unmarshal([]byte(stdout), &report))
	if !report.Applied || report.EstimatedBytes != 4 || len(report.Entries) != 1 ||
		len(report.Failures) != 1 || report.Failures[0].Path != f.output("escape") {
		t.Fatalf("partial report: %+v", report)
	}
	_, err := os.Lstat(f.output("escape"))
	requireOK(t, err)
	_, err = os.Stat(filepath.Join(f.reg.Builder.Path, "keep"))
	requireOK(t, err)
	if _, err := os.Lstat(f.output("safe")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("safe output was not removed: %v", err)
	}
	if f.snapshot(t).Maintenance != nil {
		t.Fatal("maintenance lease remains after partial apply")
	}
}

func TestInvalidInventoryAndLinkedRoot(t *testing.T) {
	ctx := context.Background()
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	inventory := filepath.Join(f.reg.Repository.StateDir, manifestName)
	for _, name := range []string{"../logs", f.reg.Builder.Path, "."} {
		f.inventory(t, output{name, "artifact"})
		code, stdout, stderr := command(ctx, f, "--apply", "--json")
		if code == 0 || stdout != "" || !strings.Contains(stderr, "invalid or duplicate output name") {
			t.Fatalf("%q: %d %q %q", name, code, stdout, stderr)
		}
	}
	requireOK(t, os.Remove(inventory))
	requireOK(t, os.Symlink(filepath.Join(f.reg.Builder.Path, "source"), inventory))
	code, stdout, stderr := command(ctx, f, "--apply", "--json")
	if code == 0 || stdout != "" || !strings.Contains(stderr, "regular inventory file") {
		t.Fatalf("linked inventory: %d %q %q", code, stdout, stderr)
	}
	requireOK(t, os.Remove(inventory))
	f.inventory(t, output{"source", "artifact"})
	requireOK(t, os.Symlink(f.reg.Builder.Path, f.output()))
	code, stdout, stderr = command(ctx, f, "--apply", "--json")
	if code == 0 || stdout != "" || !strings.Contains(stderr, "real directory") {
		t.Fatalf("linked root: %d %q %q", code, stdout, stderr)
	}
	_, err := os.Stat(filepath.Join(f.reg.Builder.Path, "source"))
	requireOK(t, err)
	if f.snapshot(t).Maintenance != nil {
		t.Fatal("maintenance lease remains after refusal")
	}
}

type leaseHooks struct {
	Store
	acquire func(context.Context, model.MaintenanceLease) error
	end     func(context.Context, string, ports.SafetyResult) error
}

func (h leaseHooks) AcquireMaintenance(ctx context.Context, lease model.MaintenanceLease) error {
	return h.acquire(ctx, lease)
}

func (h leaseHooks) EndMaintenance(ctx context.Context, token string, result ports.SafetyResult) error {
	if h.end != nil {
		return h.end(ctx, token, result)
	}
	return h.Store.EndMaintenance(ctx, token, result)
}

func TestApplyReplansUnderLease(t *testing.T) {
	ctx := context.Background()
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	f.inventory(t, output{"old", "artifact"})
	writeFile(t, f.output("old"), "old")
	writeFile(t, f.output("new"), "new-output")
	preview, err := Clean(ctx, f.reg, f.s, nil, false)
	requireOK(t, err)
	if len(preview.Entries) != 1 || preview.Entries[0].Path != f.output("old") {
		t.Fatalf("preview = %+v", preview)
	}
	hooks := leaseHooks{Store: f.s, acquire: func(ctx context.Context, lease model.MaintenanceLease) error {
		requireOK(t, f.s.AcquireMaintenance(ctx, lease))
		if snap := f.snapshot(t); snap.Maintenance == nil || *snap.Maintenance != lease {
			t.Fatalf("lease not persisted: %+v", snap.Maintenance)
		}
		if report, err := Clean(ctx, f.reg, f.s, testOwner, true); !errors.Is(err, ports.ErrMaintenanceDenied) || report != nil {
			t.Fatalf("second apply: %+v, %v", report, err)
		}
		f.inventory(t, output{"new", "artifact"})
		return nil
	}}
	report, err := Clean(ctx, f.reg, hooks, testOwner, true)
	requireOK(t, err)
	if len(report.Entries) != 1 || report.Entries[0].Path != f.output("new") || report.EstimatedBytes != 10 {
		t.Fatalf("apply = %+v", report)
	}
	_, err = os.Stat(f.output("old"))
	requireOK(t, err)
	if _, err := os.Stat(f.output("new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("new output retained: %v", err)
	}
}

func TestApplyRefusesIfLeaseWasNotConfirmed(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"resume before acquisition", "uncertain acquisition", "cancel after acquisition"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, model.BuilderDedicated)
			f.pause(t)
			f.inventory(t, output{"artifact", "artifact"})
			writeFile(t, f.output("artifact"), "keep")
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			hooks := leaseHooks{Store: f.s, acquire: func(ctx context.Context, lease model.MaintenanceLease) error {
				if name == "resume before acquisition" {
					requireOK(t, f.s.Resume(ctx))
					return f.s.AcquireMaintenance(ctx, lease)
				}
				requireOK(t, f.s.AcquireMaintenance(ctx, lease))
				if name == "uncertain acquisition" {
					return ports.ErrCommitUncertain
				}
				cancel()
				return nil
			}}
			report, err := Clean(ctx, f.reg, hooks, testOwner, true)
			if report != nil || err == nil {
				t.Fatalf("expected refusal: %+v, %v", report, err)
			}
			_, err = os.Stat(f.output("artifact"))
			requireOK(t, err)
			if snap := f.snapshot(t); snap.Maintenance != nil || !snap.CheckoutVerified {
				t.Fatalf("maintenance not released safely: %+v", snap)
			}
		})
	}
}

func TestApplyReportsRemovalFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission fixture requires an unprivileged user")
	}
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	f.inventory(t, output{"safe", "artifact"}, output{"unwritable", "output_directory"})
	writeFile(t, f.output("safe"), "ok")
	writeFile(t, f.output("unwritable", "result"), "keep")
	requireOK(t, os.Chmod(f.output("unwritable"), 0500))
	t.Cleanup(func() { requireOK(t, os.Chmod(f.output("unwritable"), 0700)) })
	code, stdout, stderr := command(context.Background(), f, "--apply", "--json")
	if code != 1 || !strings.Contains(stderr, f.output("unwritable")) {
		t.Fatalf("removal failure: %d %q %q", code, stdout, stderr)
	}
	var report Report
	requireOK(t, json.Unmarshal([]byte(stdout), &report))
	if !report.Applied || report.EstimatedBytes != 6 || len(report.Entries) != 2 ||
		len(report.Failures) != 1 || report.Failures[0].Path != f.output("unwritable") {
		t.Fatalf("removal report: %+v", report)
	}
	_, err := os.Stat(f.output("unwritable", "result"))
	requireOK(t, err)
	if _, err := os.Lstat(f.output("safe")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("safe output was not removed: %v", err)
	}
	if f.snapshot(t).Maintenance != nil {
		t.Fatal("maintenance lease remains after deletion failure")
	}
}

func TestUncertainReleaseReconcilesCommittedState(t *testing.T) {
	ctx := context.Background()
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	hooks := leaseHooks{Store: f.s, acquire: f.s.AcquireMaintenance, end: func(ctx context.Context, token string, result ports.SafetyResult) error {
		requireOK(t, f.s.EndMaintenance(ctx, token, result))
		return ports.ErrCommitUncertain
	}}
	report, err := Clean(ctx, f.reg, hooks, testOwner, true)
	requireOK(t, err)
	if !report.Applied || f.snapshot(t).Maintenance != nil {
		t.Fatalf("release not reconciled: %+v", report)
	}
}
