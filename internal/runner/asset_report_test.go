package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func assetFailures(count int) []model.AssetDiagnostic {
	all := make([]model.AssetDiagnostic, count)
	for i := range all {
		all[i] = model.AssetDiagnostic{
			Path:     fmt.Sprintf("Vendor/Group-%d/asset-%05d.bin", i%100, i),
			ObjectID: fmt.Sprintf("%064x", i),
			Diagnostic: model.Diagnostic{
				Code: "missing_lfs_object", Message: "Object missing.", Hint: "Run git lfs fetch <remote> <commit>.",
			},
		}
	}
	return all
}

func checkAssetReport(t *testing.T, dir string, job model.Job, cause error, want []model.AssetDiagnostic) {
	t.Helper()
	ref := model.JobReference(job.Sequence)
	path := filepath.Join(dir, ref+"-assets.jsonl")
	if job.Diagnostic == nil || !strings.Contains(job.Diagnostic.Hint, path) {
		t.Fatalf("no report path for %s", ref)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("report mode = %v", info.Mode())
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	in := bufio.NewReader(file)
	read := func(v any) {
		t.Helper()
		line, err := in.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(line, v); err != nil {
			t.Fatal(err)
		}
	}
	var header assetReportHeader
	read(&header)
	if header.JobID != ref || header.Commit != job.Request.Source.Commit || header.Total != len(want) || header.Error != cause.Error() {
		t.Fatal("report header does not identify this job, total and original error")
	}
	for i, a := range want {
		var got model.AssetDiagnostic
		read(&got)
		if got != a {
			t.Fatalf("report changed diagnostic %d", i)
		}
	}
	if _, err := in.ReadByte(); err != io.EOF {
		t.Fatalf("extra report data or read failure: %v", err)
	}
}

func TestLargeAssetReport(t *testing.T) {
	h := newHarness(t)
	all := assetFailures(20866)
	all[1].Code = "invalid_lfs_object"
	all[2].Path = "Vendor/żółty\nfile.bin"
	cause := errors.Join(errors.New("other cache problem"), ports.ErrAssetsMissing)
	h.assets.set(func(context.Context) ([]model.AssetDiagnostic, error) { return all, cause })
	h.enqueue("opaque-id")
	h.activate()
	job := h.waitTerminal("opaque-id")
	h.waitWorkers()

	if job.Outcome != model.OutcomeFailed || job.Diagnostic == nil || job.Diagnostic.Code != "assets_missing" ||
		!strings.Contains(job.Diagnostic.Message, "16 of 20866") || !strings.Contains(job.Diagnostic.Hint, "git lfs fetch") ||
		!slices.Equal(job.AssetDiagnostics, all[:16]) {
		t.Fatalf("incorrect job sample, count = %d, diagnostic = %v", len(job.AssetDiagnostics), job.Diagnostic)
	}
	info, err := os.Stat(h.store.StatePath())
	if err != nil || info.Size() > 32<<10 {
		t.Fatalf("oversized or unavailable state: %v, %v", info, err)
	}
	if h.proc.launches() != 0 || h.co.count("restore") != 1 || !h.snapshot().CheckoutVerified || h.repo.pinned(job.ID) {
		t.Fatal("asset failure did not restore and finalize safely")
	}
	checkAssetReport(t, h.dir, job, cause, all)
}

func TestSmallAssetFailureUnchanged(t *testing.T) {
	h := newHarness(t)
	all := assetFailures(16)
	h.assets.set(func(context.Context) ([]model.AssetDiagnostic, error) { return all, ports.ErrAssetsMissing })
	h.enqueue("small")
	h.activate()
	job := h.waitTerminal("small")
	want := model.Diagnostic{
		Code: "assets_missing", Message: "Required LFS objects are missing from the local cache, so the command was not launched.",
		Hint: "Fetch the listed objects with git lfs fetch, then resubmit the job.",
	}
	if job.Diagnostic == nil || *job.Diagnostic != want || !slices.Equal(job.AssetDiagnostics, all) {
		t.Fatal("small diagnostics changed")
	}
	if _, err := os.Lstat(filepath.Join(h.dir, "job-1-assets.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("unexpected report for small failure: %v", err)
	}
}

func TestAssetReportByteLimitAndLongErrors(t *testing.T) {
	for _, name := range []string{"escaped paths", "oversized first path", "joined error", "configuration", "mixed failures"} {
		t.Run(name, func(t *testing.T) {
			var cause error = ports.ErrAssetsMissing
			all := assetFailures(10)
			switch name {
			case "escaped paths":
				for i := range all {
					all[i].Path += strings.Repeat("<&>", 100)
				}
			case "oversized first path":
				all = all[:1]
				all[0].Path += strings.Repeat("ż", 8<<10)
			case "joined error", "configuration":
				all = nil
				cause = errors.New(strings.Repeat("błąd 🧰\n", 20000))
			case "mixed failures":
				all = all[:1]
				cause = errors.Join(errors.New(strings.Repeat("other path failed\n", 5000)), ports.ErrAssetsMissing)
			}
			h := newHarness(t, func(o *Options) {
				if name == "configuration" {
					o.RequiredPaths = func(context.Context, model.Registration, model.Job) ([]string, error) {
						return nil, cause
					}
				}
			})
			h.assets.set(func(context.Context) ([]model.AssetDiagnostic, error) { return all, cause })
			h.enqueue("long")
			h.activate()
			job := h.waitTerminal("long")
			d := job.Diagnostic
			if job.Outcome != model.OutcomeFailed || d == nil || len(d.Message) > maxAssetMessageBytes+128 ||
				!utf8.ValidString(d.Message) || strings.ContainsRune(d.Message, utf8.RuneError) {
				t.Fatal("missing, oversized or malformed summary")
			}
			data, err := json.Marshal(job.AssetDiagnostics)
			if err != nil || len(data) > 8<<10 {
				t.Fatalf("sample is %d bytes: %v", len(data), err)
			}
			if name == "mixed failures" {
				if !strings.Contains(d.Message, "omitted") || !slices.Equal(job.AssetDiagnostics, all) {
					t.Fatal("joined errors or missing object lost")
				}
			} else if len(all) > 0 {
				n := len(job.AssetDiagnostics)
				if n >= len(all) || !slices.Equal(job.AssetDiagnostics, all[:n]) ||
					!strings.Contains(d.Message, fmt.Sprintf("%d of %d", n, len(all))) {
					t.Fatalf("wrong sample or total for %d escaped entries", len(all))
				}
				if name == "escaped paths" && n == 0 || name == "oversized first path" && !strings.Contains(d.Message, "Vendor/") {
					t.Fatal("no useful sample")
				}
			} else if !strings.Contains(d.Message, "shortened") {
				t.Fatal("truncation was not disclosed")
			}
			checkAssetReport(t, h.dir, job, cause, all)
		})
	}
}

func TestAssetReportCannotReplaceExistingEntry(t *testing.T) {
	for _, kind := range []string{"file", "symlink", "hard link", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			h := newHarness(t)
			path := filepath.Join(h.dir, "job-1-assets.jsonl")
			target := filepath.Join(t.TempDir(), "keep")
			if err := os.WriteFile(target, []byte("preserve"), 0o600); err != nil {
				t.Fatal(err)
			}
			var err error
			switch kind {
			case "file":
				target = path
				err = os.WriteFile(path, []byte("preserve"), 0o600)
			case "symlink":
				err = os.Symlink(target, path)
			case "hard link":
				err = os.Link(target, path)
			case "fifo":
				err = syscall.Mkfifo(path, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			h.assets.set(func(context.Context) ([]model.AssetDiagnostic, error) {
				h.assets.set(nil)
				return assetFailures(20), ports.ErrAssetsMissing
			})
			h.enqueue("failed")
			h.enqueue("next")
			h.activate()
			job := h.waitTerminal("failed")
			next := h.waitTerminal("next")
			h.waitWorkers()
			if job.Outcome != model.OutcomeFailed || len(job.AssetDiagnostics) != 16 ||
				job.Diagnostic == nil || !strings.Contains(job.Diagnostic.Message, "16 of 20") ||
				!strings.Contains(job.Diagnostic.Hint, "could not be saved") || !strings.Contains(job.Diagnostic.Hint, "git lfs fetch") {
				t.Fatalf("missing fallback summary: %v", job.Diagnostic)
			}
			if next.Outcome != model.OutcomeSucceeded || h.proc.launches() != 1 || h.co.count("restore") != 2 ||
				!h.snapshot().CheckoutVerified || h.repo.pinned("failed") || h.repo.pinned("next") {
				t.Fatal("report publication failure interfered with restore, finalization or dispatch")
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("existing entry was replaced: %v", err)
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != "preserve" {
				t.Fatalf("target changed: %v", err)
			}
			if temps, err := filepath.Glob(filepath.Join(h.dir, ".xq-assets-*")); err != nil || len(temps) != 0 {
				t.Fatalf("temporary reports remain: %v, %v", temps, err)
			}
		})
	}
}

func TestAssetReportRejectsLinkedStateDirectory(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "redirect")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeAssetReport(link, "job-1-assets.jsonl", assetReportHeader{}, nil); err == nil {
		t.Fatal("wrote through a redirected state directory")
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected entries in link target: %v, %v", entries, err)
	}
}

func TestAssetReportFailurePreservesRestoreBlock(t *testing.T) {
	h := newHarness(t)
	if err := os.Mkdir(filepath.Join(h.dir, "job-1-assets.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.assets.set(func(context.Context) ([]model.AssetDiagnostic, error) {
		return assetFailures(20), ports.ErrAssetsMissing
	})
	h.co.set(func(c *fakeCheckout) { c.restore = func() error { return errors.New("builder changed") } })
	h.enqueue("failed")
	h.enqueue("next")
	h.activate()
	job := h.waitTerminal("failed")
	h.waitWorkers()
	snap := h.snapshot()
	if job.Outcome != model.OutcomeFailed || job.Diagnostic == nil || !strings.Contains(job.Diagnostic.Hint, "could not be saved") ||
		snap.Block == nil || snap.Block.Diagnostic.Code != "restore_failed" || snap.Block.Active == nil ||
		snap.Block.Active.JobID != job.ID || snap.CheckoutVerified || h.proc.launches() != 0 ||
		!h.repo.pinned(job.ID) || !h.repo.pinned("next") || snap.Jobs[1].Phase != model.PhaseQueued {
		t.Fatal("report error obscured a failed restore or lost its lease, pins or successor")
	}
}

func TestCancelledAssetReport(t *testing.T) {
	h := newHarness(t)
	all := assetFailures(27)
	reached := make(chan struct{})
	h.assets.set(func(ctx context.Context) ([]model.AssetDiagnostic, error) {
		close(reached)
		<-ctx.Done()
		return all, ctx.Err()
	})
	h.enqueue("interrupted")
	h.activate()
	<-reached
	if _, err := h.store.Cancel(t.Context(), "interrupted", time.Now()); err != nil {
		t.Fatal(err)
	}
	job := h.waitTerminal("interrupted")
	h.waitWorkers()
	if job.Outcome != model.OutcomeCancelled || job.Diagnostic == nil || job.Diagnostic.Code != "asset_check_cancelled" ||
		!strings.Contains(job.Diagnostic.Message, "16 of 27") || h.proc.launches() != 0 ||
		h.co.count("restore") != 1 || !h.snapshot().CheckoutVerified || h.repo.pinned(job.ID) {
		t.Fatal("cancelled asset check lost its partial diagnostics or did not restore")
	}
	checkAssetReport(t, h.dir, job, context.Canceled, all)
}
