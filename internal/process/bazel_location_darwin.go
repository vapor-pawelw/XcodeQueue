//go:build darwin

package process

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// A wrapper can put its output base anywhere. Keep the location of the
// observed JVM for a later targeted check. Never persist its argv, server
// connection record or command output. This can only narrow verification.
type bazelLocationRecord struct {
	Start    string             `json:"start"`
	Base     string             `json:"base,omitempty"`
	Identity model.FileIdentity `json:"identity"`
	Lock     model.FileIdentity `json:"lock"`
	Multiple bool               `json:"multiple,omitempty"`
}

func bazelLocationPath(loc ports.LogLocation) (string, error) {
	path, err := LogPath(loc)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(path, ".log") + ".bazel", nil
}

func identifyBazelBase(base string, since startTime) (bazelLocationRecord, bool) {
	var zero bazelLocationRecord
	root, err := os.Lstat(base)
	if err != nil || !root.IsDir() {
		return zero, false
	}
	lock, err := os.Lstat(filepath.Join(base, "lock"))
	if err != nil || !lock.Mode().IsRegular() || startTimeOf(lock.ModTime()).before(since) {
		return zero, false
	}
	id, err := fileid.Of(root)
	if err != nil {
		return zero, false
	}
	lockID, err := fileid.Of(lock)
	if err != nil {
		return zero, false
	}
	return bazelLocationRecord{Start: since.String(), Base: base, Identity: id, Lock: lockID}, true
}

// A fast client may run entirely between samples. Its server provides a
// second, independent source of evidence: Bazel's own client record in the
// output base. This only enlists the adapter. The normal completion probe
// still has to account for every survivor and acquire every command lock.
func (h *handle) recordBazelUse(scan scanResult, exit time.Time) {
	if len(scan.jvms) == 0 || recordedBazelClient(h.daemonTools) || len(h.s.opts.ToolChecks) != 0 {
		return
	}
	if _, enabled := h.s.daemonTool("bazel"); !enabled {
		return
	}
	root := bazelBuilderRoot(h.spec)
	if root == "" || !launchMatches(h.spec.Log, h.identity) {
		return
	}
	for _, p := range scan.jvms {
		if startTimeOf(exit).before(p.Start) {
			continue
		}
		ws, err := processCwd(p.PID)
		if err != nil || ws != root && !strings.HasPrefix(ws, root+"/") {
			continue
		}
		dir, err := verifiedBazelDirectory(h.spec, p)
		if err != nil || !bazelClientInWindow(filepath.Dir(dir), ws, h.start, exit) {
			continue
		}
		if now, err := readProc(p.PID); err != nil || now != p {
			continue
		}
		h.daemonTools = addTool(h.daemonTools, "bazel")
		h.persistTools()
		h.log.note("verified Bazel client record for this launch")
		return
	}
}

// Only the original supervisor reads the startup file here. Rechecks use
// their existing descriptor so closing another one cannot drop a held lock.
func bazelClientInWindow(base, workspace string, since startTime, exit time.Time) bool {
	if !serverRecordMatches(base, "DO_NOT_BUILD_HERE", workspace) {
		return false
	}
	f, err := os.OpenFile(filepath.Join(base, "lock"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	raw, written, err := readBazelClient(base, f, since, exit)
	if err != nil {
		return false
	}
	client, ok := matchBazelClient(raw, workspace)
	if !ok {
		return false
	}
	p, err := client.owner(exit)
	if err != nil {
		return false
	}
	if p == nil {
		return true
	}
	// Another client can take the same workspace's command lock before
	// the wrapper exits. A live client is a reason to run the check too.
	// Verify its identity without relying on the executable's filename.
	if p.Start.before(since) || startTimeOf(written).before(p.Start) {
		return false
	}
	cwd, err := processCwd(client.pid)
	return err == nil && cwd == client.cwd
}

func (h *handle) captureBazelLocation() {
	if !recordedBazelClient(h.daemonTools) || h.start == (startTime{}) || len(h.bazelLocation) != 0 {
		return
	}
	// The same checkout may have unrelated warm JVMs. Only consider
	// matching servers whose client took the lock during this launch.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var found bazelLocationRecord
	err := h.s.visitBazelProcesses(ctx, h.spec, nil, func(p procInfo, _ bool) error {
		if p.Comm != "java" {
			return nil
		}
		dir, err := verifiedBazelDirectory(h.spec, p)
		if err != nil {
			return nil
		}
		base, err := filepath.EvalSymlinks(filepath.Dir(dir))
		if err != nil || base == "/" {
			return nil
		}
		record, ok := identifyBazelBase(base, h.start)
		if !ok {
			return nil
		}
		if now, err := readProc(p.PID); err != nil || now != p {
			return nil
		}
		if found.Start != "" && found != record {
			found = bazelLocationRecord{Start: h.start.String(), Multiple: true}
		} else {
			found = record
		}
		return nil
	})
	if err == nil && found.Start != "" {
		h.bazelLocation, _ = json.Marshal(found)
	}
}

// Only the worker handling the original refusal writes a sidecar. A failed
// write leaves the refusal intact and the same options as a legacy job.
func (h *handle) saveBazelLocation() {
	h.captureBazelLocation()
	if len(h.bazelLocation) == 0 {
		return
	}
	path, err := bazelLocationPath(h.spec.Log)
	if err != nil || writeJobEvidence(path, h.bazelLocation) != nil {
		h.log.note("could not save the Bazel output base for a later check")
	}
}

var (
	checkRecordedBase   = &bazelRecordError{"recorded_base_changed", "the original Bazel output base or its client lock is no longer available"}
	checkLocationRecord = &bazelRecordError{"location_record_unreadable", "could not confirm the original Bazel location record"}
	checkMultipleBases  = &bazelRecordError{"multiple_output_bases", "multiple Bazel output bases were used in this checkout"}
)

func recordedBazelBase(loc ports.LogLocation, since startTime) (string, error) {
	path, err := bazelLocationPath(loc)
	if err != nil {
		return "", checkLocationRecord
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", checkLocationRecord
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 16<<10 || info.Mode().Perm()&0077 != 0 ||
		info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return "", checkLocationRecord
	}
	var record bazelLocationRecord
	buf := make([]byte, info.Size())
	if _, err := f.ReadAt(buf, 0); err != nil || json.Unmarshal(buf, &record) != nil || record.Start != since.String() {
		return "", checkLocationRecord
	}
	if record.Multiple {
		return "", checkMultipleBases
	}
	base, err := filepath.EvalSymlinks(record.Base)
	if err != nil || !filepath.IsAbs(base) || base == "/" || base != record.Base {
		return "", checkRecordedBase
	}
	if now, ok := identifyBazelBase(base, since); !ok || now != record {
		return "", checkRecordedBase
	}
	return base, nil
}
