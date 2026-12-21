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
// connection record or command output. Location alone cannot prove exit.
type bazelLocationRecord struct {
	Start    string             `json:"start"`
	Base     string             `json:"base,omitempty"`
	Identity model.FileIdentity `json:"identity"`
	Lock     model.FileIdentity `json:"lock"`
	Multiple bool               `json:"multiple,omitempty"`
	Version  int                `json:"version,omitempty"`
	Server   bazelServerRecord  `json:"server,omitzero"`
}

// Keep the kernel identity of the JVM and the exact records it served.
// The startup file will be truncated in place by the next Bazel client.
type bazelServerRecord struct {
	PID       int                `json:"pid"`
	Start     string             `json:"start"`
	Directory model.FileIdentity `json:"directory"`
	Cmdline   model.FileIdentity `json:"cmdline"`
	ClientPID int                `json:"client_pid"`
	ClientAt  time.Time          `json:"client_at"`
}

// A discovered path has no receipt. Neither a CLI hint nor a cache search
// can populate this field. Include the actual sidecar in the second check.
type bazelReceipt struct {
	bazelLocationRecord
	file bazelFileStamp
}

func (r bazelReceipt) kind() string {
	switch {
	case r.Base == "":
		return "not_recorded"
	case r.Server != (bazelServerRecord{}):
		return "server_identity"
	case r.Version != 0:
		return "incomplete"
	default:
		return "base_identity"
	}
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
func observedBazelClient(base, workspace string, since startTime, exit time.Time) (bazelClientRecord, time.Time, bool) {
	if !serverRecordMatches(base, "DO_NOT_BUILD_HERE", workspace) {
		return bazelClientRecord{}, time.Time{}, false
	}
	f, err := os.OpenFile(filepath.Join(base, "lock"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return bazelClientRecord{}, time.Time{}, false
	}
	defer f.Close()
	raw, written, err := readBazelClient(base, f, since, exit)
	if err != nil {
		return bazelClientRecord{}, time.Time{}, false
	}
	client, ok := matchBazelClient(raw, workspace)
	return client, written, ok
}

func bazelClientInWindow(base, workspace string, since startTime, exit time.Time) bool {
	client, written, ok := observedBazelClient(base, workspace, since, exit)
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

// Only the original worker can make this observation. A partial observation
// still helps locate the base, but cannot take the legacy verification path.
func (h *handle) captureBazelServer(location bazelLocationRecord, p procInfo) bazelServerRecord {
	var zero bazelServerRecord
	ws, err := processCwd(p.PID)
	if err != nil || h.exitedAt == nil || startTimeOf(*h.exitedAt).before(p.Start) {
		return zero
	}
	client, written, ok := observedBazelClient(location.Base, ws, h.start, *h.exitedAt)
	if !ok {
		return zero
	}
	// Before group cleanup we deliberately keep the exited leader's PID
	// reserved. Only that exact, kernel-confirmed zombie counts as stopped.
	owner, err := client.owner(written)
	if err != nil || owner != nil && !(owner.Zombie && owner.PID == h.identity.PID && owner.Start == h.start) {
		return zero
	}
	dir := filepath.Join(location.Base, "server")
	server, err := os.Lstat(dir)
	if err != nil || !server.IsDir() {
		return zero
	}
	cmd, err := os.Lstat(filepath.Join(dir, "cmdline"))
	if err != nil || !cmd.Mode().IsRegular() {
		return zero
	}
	dirID, dirErr := fileid.Of(server)
	cmdID, cmdErr := fileid.Of(cmd)
	if again, ok := identifyBazelBase(location.Base, h.start); !ok || again != location || dirErr != nil || cmdErr != nil {
		return zero
	}
	return bazelServerRecord{PID: p.PID, Start: p.Start.String(), Directory: dirID, Cmdline: cmdID,
		ClientPID: client.pid, ClientAt: written.UTC()}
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
		record.Server = h.captureBazelServer(record, p)
		record.Version = 1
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

func recordedBazelBase(loc ports.LogLocation, since startTime) (bazelReceipt, error) {
	var zero bazelReceipt
	path, err := bazelLocationPath(loc)
	if err != nil {
		return zero, checkLocationRecord
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return zero, nil
	}
	if err != nil {
		return zero, checkLocationRecord
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 16<<10 || info.Mode().Perm()&0077 != 0 ||
		info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return zero, checkLocationRecord
	}
	var record bazelLocationRecord
	buf := make([]byte, info.Size())
	if _, err := f.ReadAt(buf, 0); err != nil || json.Unmarshal(buf, &record) != nil || record.Start != since.String() ||
		record.Version != 0 && record.Version != 1 || record.Version == 0 && record.Server != (bazelServerRecord{}) {
		return zero, checkLocationRecord
	}
	stamp, ok := bazelStamp(info)
	again, err := os.Lstat(path)
	if !ok || err != nil || !stamp.matches(again) {
		return zero, checkLocationRecord
	}
	if record.Multiple {
		return zero, checkMultipleBases
	}
	base, err := filepath.EvalSymlinks(record.Base)
	if err != nil || !filepath.IsAbs(base) || base == "/" || base != record.Base {
		return zero, checkRecordedBase
	}
	if now, ok := identifyBazelBase(base, since); !ok || now.Identity != record.Identity || now.Lock != record.Lock {
		return zero, checkRecordedBase
	}
	return bazelReceipt{record, stamp}, nil
}
