package runner

import (
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"xcodequeue/internal/model"
)

const maxAssetMessageBytes = 1024

// assetFailure keeps the record shared by state, wait and status small. The
// supplementary report is best effort, never a prerequisite for restoration.
func (r *run) assetFailure(e end, detail string) end {
	sample, notice := model.AssetDiagnosticPreview(e.assets)
	longMessage := e.diag != nil && len(e.diag.Message) > maxAssetMessageBytes
	if notice == "" && !longMessage && len(detail) <= maxAssetMessageBytes {
		return e
	}
	if e.diag == nil {
		// Cancellation may return the diagnostics collected so far.
		e.diag = &model.Diagnostic{Code: "asset_check_cancelled", Message: "The LFS asset check was cancelled."}
	}
	d := e.diag
	if longMessage {
		d.Message = fmt.Sprintf("%s (message shortened from %d bytes).", assetPreview(d.Message, maxAssetMessageBytes), len(d.Message))
	} else if len(detail) > maxAssetMessageBytes {
		// ErrAssetsMissing can be joined with many other per-path errors.
		d.Message += fmt.Sprintf(" Additional error details omitted from this summary (%d bytes).", len(detail))
	}
	if notice != "" {
		d.Message += " " + notice
		if d.Code == "assets_missing" {
			d.Hint = "Run git lfs fetch <remote> <commit> for this repository, then resubmit the job."
		}
	}
	ref := model.JobReference(r.job.Sequence)
	name := ref + "-assets.jsonl"
	header := assetReportHeader{JobID: ref, Commit: r.commit(), Total: len(e.assets), Error: detail}
	hint := fmt.Sprintf("Open %q for the full LFS report.", filepath.Join(r.w.stateDir, name))
	if err := writeAssetReport(r.w.stateDir, name, header, e.assets); err != nil {
		r.w.logf("save LFS report for %s: %v", ref, err)
		hint = "The full LFS report could not be saved. Check free space and write access in the queue state directory."
		if errors.Is(err, os.ErrExist) {
			hint = fmt.Sprintf("The full LFS report could not be saved. An entry named %q already exists in the queue state directory.", name)
		}
	}
	d.Hint = strings.TrimSpace(d.Hint + " " + hint)
	e.assets = slices.Clone(sample)
	return e
}

func assetPreview(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + "…"
}

// The first JSON line identifies the job and retains the original error.
// Subsequent lines are the complete asset records in materializer order.
type assetReportHeader struct {
	JobID  string `json:"job_id"`
	Commit string `json:"commit"`
	Total  int    `json:"total"`
	Error  string `json:"error"`
}

func writeAssetReport(dir, name string, header assetReportHeader, all []model.AssetDiagnostic) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("the queue state directory is a link or not a directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("the queue state directory changed while opening")
	}
	tmp := ".xq-assets-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	defer f.Close()
	out := bufio.NewWriter(f)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(header); err != nil {
		return err
	}
	for i := range all {
		if err := enc.Encode(&all[i]); err != nil {
			return err
		}
	}
	if err := out.Flush(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Publish only a complete file. Link never follows or replaces an
	// existing destination, including a symlink, hard link or FIFO.
	return root.Link(tmp, name)
}
