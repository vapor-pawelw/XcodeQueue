//go:build darwin

package process

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"xcodequeue/internal/ports"
)

func originalBazelLaunch(c clientCompletion) error {
	if !launchMatches(c.spec.Log, *c.leader) {
		return checkClientEvidence
	}
	tools, err := readEvidence(c.spec.Log)
	if err != nil || !recordedBazelClient(tools) {
		return checkClientEvidence
	}
	return nil
}

// The JVM removes its live records on idle shutdown. For a completed
// client that needs positive evidence, require the original launch journal,
// the original output base, and a stopped client and server.
// The client lock only serializes startup. It cannot certify an idle JVM,
// so checkBazel requires *no* remaining server on either side of this check.
func checkRetiredBazel(ctx context.Context, c clientCompletion, since startTime, rescan func() error) error {
	spec := c.spec
	if err := originalBazelLaunch(c); err != nil {
		return err
	}
	base, err := retiredBazelBase(ctx, spec, since)
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(base.path, "lock"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return &bazelRecordError{"startup_record_unavailable", "could not open the original Bazel client lock"}
	}
	defer func() {
		if lock != nil {
			lock.Close()
		}
	}()
	// Match Bazel's nonblocking fcntl lock on byte zero. Never create,
	// truncate or clear the client's record, or start a replacement server.
	fl := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0, Len: 1}
	if err := syscall.FcntlFlock(lock.Fd(), syscall.F_SETLK, &fl); err != nil {
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
			return &bazelRecordError{"startup_busy", "another process holds the Bazel startup lock"}
		}
		return &bazelRecordError{"startup_lock_unavailable", "could not obtain the Bazel startup lock"}
	}
	before, err := retiredBazelEvidence(spec, base, lock, since)
	if err != nil {
		return err
	}
	if err := rescan(); err != nil {
		return err
	}
	if members, err := liveMembers(c.leader); err != nil || len(members) != 0 {
		return &bazelRecordError{"group_changed", "the original job group could not be verified stopped"}
	}
	if err := originalBazelLaunch(c); err != nil {
		return err
	}
	current, err := retiredBazelBase(ctx, spec, since)
	if err != nil {
		return err
	}
	if current != base {
		return checkRecordedBase
	}
	after, err := retiredBazelEvidence(spec, base, lock, since)
	if err != nil {
		return err
	}
	if before != after {
		return checkRetiredServer
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	spec.ClientExit.Recheck.StartupLock = lock
	lock = nil
	return nil
}

// Keep location discovery independent of liveness. Never run Bazel to
// find a path: that could replace the records we need to inspect.
type bazelBase struct {
	path    string
	receipt bazelReceipt
}

func retiredBazelBase(ctx context.Context, spec ports.ProcessSpec, since startTime) (bazelBase, error) {
	return locateBazelBase(ctx, spec, since, spec.ClientExit.Recheck.BazelLocation)
}

var checkHint = &bazelRecordError{"hint_mismatch", "the supplied Bazel location does not match the recorded job"}

func locateBazelBase(ctx context.Context, spec ports.ProcessSpec, since startTime, loc ports.BazelLocation) (bazelBase, error) {
	var zero bazelBase
	root := bazelBuilderRoot(spec)
	dir, err := filepath.EvalSymlinks(spec.Directory)
	if root == "" || err != nil || dir != root && !strings.HasPrefix(dir, root+"/") {
		return zero, checkBuilder
	}
	receipt, err := recordedBazelBase(spec.Log, since)
	if err != nil {
		return zero, err
	}
	recorded := receipt.Base
	var hint string
	if loc.OutputBase != "" {
		hint, err = filepath.EvalSymlinks(loc.OutputBase)
		if err != nil || hint == "/" {
			return zero, &bazelRecordError{"hint_unavailable", "could not resolve the supplied Bazel output base"}
		}
	}
	paths, roots, err := bazelOutputPaths(spec, root, dir, hint, recorded)
	if err != nil {
		return zero, err
	}
	found, err := recentBazelBase(paths, since)
	if err != nil {
		return zero, err
	}

	// Explicit startup flags in the command remain authoritative. With
	// neither a recorded location nor an exact hint, look for a wrapper's
	// workspace marker. If the caller narrows the search, require a match
	// inside that root even when a direct candidate was available.
	if loc.SearchRoot != "" || (hint == "" && recorded == "" && len(roots) > 0) {
		searchRoots := roots
		if loc.SearchRoot != "" {
			searchRoots = []string{loc.SearchRoot}
		}
		matches, err := searchBazelBases(ctx, root, dir, searchRoots, loc.SearchRoot != "")
		if err != nil {
			return zero, err
		}
		candidate, err := recentBazelBase(matches, since)
		if err != nil {
			return zero, err
		}
		switch {
		case found != "" && candidate != "" && found != candidate:
			// A wrapper may have used both the outer and nested bases.
			return zero, checkMultipleBases
		case loc.SearchRoot != "" && (found != "" || len(roots) == 0) && candidate != found:
			return zero, checkHint
		case candidate != "":
			found = candidate
		}
	}
	if found == "" {
		return zero, &bazelRecordError{"output_base_not_found", "could not locate the original Bazel output base. Use doctor --bazel JOB --bazel-search-root PATH for a custom cache without starting Bazel"}
	}
	if recorded != "" && found != recorded || hint != "" && found != hint {
		return zero, checkHint
	}
	return bazelBase{found, receipt}, nil
}

// Do not open the lock during discovery. Closing another descriptor to
// this inode would release the process's fcntl guard during the second scan.
func recentBazelBase(paths []string, since startTime) (string, error) {
	var found string
	for _, path := range paths {
		base, err := filepath.EvalSymlinks(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", checkBasePath
		}
		info, err := os.Lstat(filepath.Join(base, "lock"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return "", checkStartupFile
		}
		if startTimeOf(info.ModTime()).before(since) {
			continue
		}
		if found != "" && found != base {
			return "", checkMultipleBases
		}
		found = base
	}
	return found, nil
}

func bazelOutputPaths(spec ports.ProcessSpec, root, dir, supplied, recorded string) ([]string, []string, error) {
	var output, userRoot string
	for i, arg := range spec.Argv {
		key, value, hasValue := strings.Cut(arg, "=")
		var dest *string
		switch key {
		case "--output_base":
			dest = &output
		case "--output_user_root":
			dest = &userRoot
		default:
			continue
		}
		if !hasValue && i+1 < len(spec.Argv) {
			value = spec.Argv[i+1]
		}
		if !filepath.IsAbs(value) || *dest != "" {
			return nil, nil, &bazelRecordError{"ambiguous_flags", "ambiguous Bazel output path in the recorded command"}
		}
		*dest = value
	}
	if output != "" {
		return []string{output}, nil, nil
	}

	var paths []string
	roots := []string{userRoot}
	if userRoot == "" {
		roots = bazelDefaultRoots()
		for _, path := range []string{spec.BazelOutputBase, supplied, recorded} {
			if path != "" {
				paths = append(paths, path)
			}
		}
	}
	for ws := dir; ws != "/"; ws = filepath.Dir(ws) {
		// Bazel uses MD5 of the absolute workspace name as a directory key.
		key := fmt.Sprintf("%x", md5.Sum([]byte(ws)))
		for _, r := range roots {
			paths = append(paths, filepath.Join(r, key))
		}
		if ws == root {
			if userRoot != "" {
				return paths, nil, nil
			}
			return paths, roots, nil
		}
	}
	return nil, nil, checkWorkspace
}

func bazelDefaultRoots() []string {
	u, err := user.Current()
	if err != nil {
		return nil
	}
	name := "_bazel_" + u.Username
	// Bazel 9 moved the macOS default from /var/tmp to the cache directory.
	roots := []string{filepath.Join("/var/tmp", name)}
	// The operator requesting a recheck can have different XDG settings
	// from the original worker.
	cache, _ := os.UserCacheDir()
	home, _ := os.UserHomeDir()
	for _, path := range []string{os.Getenv("XDG_CACHE_HOME"), cache, filepath.Join(home, ".cache")} {
		if filepath.IsAbs(path) {
			roots = append(roots, filepath.Join(path, "bazel", name))
		}
	}
	return roots
}

type retiredEvidence struct {
	client, cmdline       string
	lock, server, command bazelFileStamp
}

// Keep the original refusal category for older report consumers. A metadata
// mismatch does not necessarily mean a second client ran. Report only the
// condition we actually observed on this descriptor and path.
type clientRecordMismatch struct {
	issue    string
	offsetMS *int64
}

func (e *clientRecordMismatch) Error() string {
	return "the last Bazel client record cannot be verified (" + e.issue + ")"
}

// Keep discovery strict. An invocation outside the job window is never
// evidence that this job ran Bazel.
func readBazelClient(base string, lock *os.File, since startTime, exit time.Time) (string, time.Time, error) {
	client, stamp, err := readBazelStartupFile(base, lock)
	if err != nil {
		return "", time.Time{}, err
	}
	if issue := bazelClientWindow(stamp.modified, since, exit); issue != nil {
		return "", time.Time{}, issue
	}
	return client, stamp.modified, nil
}

func bazelClientWindow(written time.Time, since startTime, exit time.Time) *clientRecordMismatch {
	switch {
	case startTimeOf(written).before(since):
		offset := written.Sub(time.Unix(since.Sec, int64(since.Usec)*1000)).Milliseconds()
		return &clientRecordMismatch{issue: "before_launch", offsetMS: &offset}
	case written.After(exit):
		offset := written.Sub(exit).Milliseconds()
		return &clientRecordMismatch{issue: "after_exit", offsetMS: &offset}
	}
	return nil
}

// Match the descriptor to Bazel's actual client record on both sides of
// the read. The caller supplies the descriptor to preserve any fcntl lock.
func readBazelStartupFile(base string, lock *os.File) (string, bazelFileStamp, error) {
	var zero bazelFileStamp
	held, err := lock.Stat()
	path := filepath.Join(base, "lock")
	info, statErr := os.Lstat(path)
	switch {
	case err != nil || statErr != nil:
		return "", zero, &clientRecordMismatch{issue: "metadata_unavailable"}
	case !os.SameFile(info, held):
		return "", zero, &clientRecordMismatch{issue: "file_changed"}
	case !info.Mode().IsRegular():
		return "", zero, &clientRecordMismatch{issue: "not_regular"}
	case info.Sys().(*syscall.Stat_t).Nlink != 1:
		return "", zero, &clientRecordMismatch{issue: "unexpected_link_count"}
	}
	stamp, stable := bazelStamp(info)
	client, ok := readBazelRecord(lock, 4096, info.ModTime())
	after, err := os.Lstat(path)
	if !stable || !stamp.matches(held) || !ok || err != nil || !stamp.matches(after) || after.Sys().(*syscall.Stat_t).Nlink != 1 {
		return "", zero, checkStartupFile
	}
	return client, stamp, nil
}

func retiredBazelEvidence(spec ports.ProcessSpec, base bazelBase, lock *os.File, since startTime) (retiredEvidence, error) {
	var evidence retiredEvidence
	exit := spec.ClientExit.At
	client, stamp, err := readBazelStartupFile(base.path, lock)
	if err != nil {
		return evidence, err
	}
	evidence.client, evidence.lock = client, stamp
	issue := bazelClientWindow(stamp.modified, since, exit)
	if issue != nil && (issue.issue != "after_exit" || base.receipt.Base == "") {
		return evidence, issue
	}
	dir := filepath.Join(base.path, "server")
	server, err := os.Lstat(dir)
	if err != nil || !server.IsDir() || server.Mode().Perm()&0077 != 0 ||
		server.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || server.ModTime().Before(exit) {
		return evidence, &bazelRecordError{"retirement_unconfirmed", "no matching Bazel server retirement after client exit"}
	}
	serverStamp, ok := bazelStamp(server)
	if !ok {
		return evidence, checkServerDir
	}
	evidence.server = serverStamp
	for _, name := range []string{"server.pid.txt", "server_info.rawproto", "command_port", "request_cookie", "response_cookie"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return evidence, &bazelRecordError{"server_files_present", "Bazel still has live or incomplete server records"}
		}
	}
	cmdPath := filepath.Join(dir, "cmdline")
	f, err := os.OpenFile(cmdPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return evidence, checkArgvRecord
	}
	defer f.Close()
	cmd, err := f.Stat()
	if err != nil || cmd.Sys().(*syscall.Stat_t).Nlink != 1 {
		return evidence, checkArgvRecord
	}
	commandStamp, stable := bazelStamp(cmd)
	cmdline, ok := readBazelRecord(f, 256<<10, exit)
	if !stable || !ok {
		return evidence, checkArgvRecord
	}
	evidence.cmdline, evidence.command = cmdline, commandStamp
	layout, err := bazelServerLayout(spec, strings.Split(cmdline, "\x00"))
	if err != nil {
		return evidence, err
	}
	actual, err := filepath.EvalSymlinks(layout.output)
	if err != nil || actual != base.path || !serverRecordMatches(base.path, "DO_NOT_BUILD_HERE", layout.workspace) {
		return evidence, checkWorkspaceFile
	}
	jobDir, err := filepath.EvalSymlinks(spec.Directory)
	if err != nil || !relatedBazelWorkspace(jobDir, layout.workspace) {
		return evidence, &bazelRecordError{"other_workspace", "the retired server belongs to a different workspace in the builder"}
	}
	record, ok := matchBazelClient(client, layout.workspace)
	if !ok {
		return evidence, checkClientStopped
	}
	if issue != nil || base.receipt.Server != (bazelServerRecord{}) {
		if err := base.receipt.verifyRetirement(since, spec.ClientExit, evidence, record.pid); err != nil {
			return evidence, err
		}
	}
	ownerBoundary := exit
	if issue != nil {
		// The later owner may have been born after the original exit.
		// Comparing its birth to that exit would mistake it for PID reuse.
		ownerBoundary = stamp.modified
	}
	if owner, err := record.owner(ownerBoundary); err != nil || owner != nil {
		return evidence, checkClientStopped
	}
	if current, err := os.Lstat(cmdPath); err != nil || !commandStamp.matches(current) {
		return evidence, checkArgvRecord
	}
	if current, err := os.Lstat(dir); err != nil || !serverStamp.matches(current) {
		return evidence, checkServerDir
	}
	return evidence, nil
}

var checkClientStopped = &bazelRecordError{"client_unconfirmed", "the Bazel client record does not confirm a stopped client in this workspace"}

// The startup file identifies the most recent client of this workspace.
// Recognizing the record is separate from verifying that its owner exited.
type bazelClientRecord struct {
	pid int
	cwd string
}

func matchBazelClient(client, workspace string) (bazelClientRecord, bool) {
	pidLine, rest, _ := strings.Cut(client, "\n")
	pid, err := strconv.ParseInt(strings.TrimPrefix(pidLine, "pid="), 10, 32)
	if err != nil || pid <= 1 || pidLine != "pid="+strconv.FormatInt(pid, 10) {
		return bazelClientRecord{}, false
	}
	suffix, ok := strings.CutPrefix(rest, "owner=client\ncwd=")
	cwd, _, _ := strings.Cut(suffix, "\n")
	if !ok || !filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd {
		return bazelClientRecord{}, false
	}
	physical, err := filepath.EvalSymlinks(cwd)
	if err != nil || physical != workspace && !strings.HasPrefix(physical, workspace+"/") {
		return bazelClientRecord{}, false
	}
	return bazelClientRecord{pid: int(pid), cwd: physical}, true
}

// A PID still in use can only be discounted if the kernel reports a
// different process born after this client wrote its record or exited.
func (c bazelClientRecord) owner(boundary time.Time) (*procInfo, error) {
	p, err := readProc(c.pid)
	if errors.Is(err, errNoProcess) || err == nil && startTimeOf(boundary).before(p.Start) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func readBazelRecord(f *os.File, limit int64, exit time.Time) (string, bool) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit ||
		info.ModTime().After(exit) || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return "", false
	}
	buf := make([]byte, info.Size())
	_, err = f.ReadAt(buf, 0)
	return string(buf), err == nil
}
