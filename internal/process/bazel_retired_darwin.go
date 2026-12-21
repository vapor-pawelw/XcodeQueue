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

// The JVM removes its live records on idle shutdown. For a completed
// client that needs positive evidence, require the original launch journal,
// a last Bazel client in that job's lifetime and a matching output base.
// The client lock only serializes startup. It cannot certify an idle JVM,
// so checkBazel requires *no* remaining server on either side of this check.
func checkRetiredBazel(ctx context.Context, c clientCompletion, since startTime, rescan func() error) error {
	spec := c.spec
	if !launchMatches(spec.Log, *c.leader) {
		return errors.New("could not match the original Bazel job launch")
	}
	tools, err := readEvidence(spec.Log)
	if err != nil || !recordedBazelClient(tools) {
		return errors.New("the original worker did not record a Bazel client. A wrapper alone cannot confirm server activity")
	}
	base, err := retiredBazelBase(ctx, spec, since)
	if err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(base, "lock"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("could not open the original Bazel client lock")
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
		return errors.New("the Bazel output base is busy or its startup lock is unavailable")
	}
	before, err := retiredBazelEvidence(spec, base, lock, since)
	if err != nil {
		return err
	}
	if err := rescan(); err != nil {
		return err
	}
	if members, err := liveMembers(c.leader); err != nil || len(members) != 0 {
		return errors.New("the original job group could not be verified stopped")
	}
	if current, err := retiredBazelBase(ctx, spec, since); err != nil || current != base {
		return errors.New("the Bazel output base changed during verification")
	}
	after, err := retiredBazelEvidence(spec, base, lock, since)
	if err != nil || before != after {
		return errors.New("the retired Bazel server records changed during verification")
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
func retiredBazelBase(ctx context.Context, spec ports.ProcessSpec, since startTime) (string, error) {
	return locateBazelBase(ctx, spec, since, spec.ClientExit.Recheck.BazelLocation)
}

var checkHint = &bazelRecordError{"hint_mismatch", "the supplied Bazel location does not match the recorded job"}

func locateBazelBase(ctx context.Context, spec ports.ProcessSpec, since startTime, loc ports.BazelLocation) (string, error) {
	root := bazelBuilderRoot(spec)
	dir, err := filepath.EvalSymlinks(spec.Directory)
	if root == "" || err != nil || dir != root && !strings.HasPrefix(dir, root+"/") {
		return "", checkBuilder
	}
	recorded, err := recordedBazelBase(spec.Log, since)
	if err != nil {
		return "", err
	}
	var hint string
	if loc.OutputBase != "" {
		hint, err = filepath.EvalSymlinks(loc.OutputBase)
		if err != nil || hint == "/" {
			return "", &bazelRecordError{"hint_unavailable", "could not resolve the supplied Bazel output base"}
		}
	}
	paths, roots, err := bazelOutputPaths(spec, root, dir, hint, recorded)
	if err != nil {
		return "", err
	}
	found, err := recentBazelBase(paths, since)
	if err != nil {
		return "", err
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
			return "", err
		}
		candidate, err := recentBazelBase(matches, since)
		if err != nil {
			return "", err
		}
		switch {
		case found != "" && candidate != "" && found != candidate:
			// A wrapper may have used both the outer and nested bases.
			return "", checkMultipleBases
		case loc.SearchRoot != "" && (found != "" || len(roots) == 0) && candidate != found:
			return "", checkHint
		case candidate != "":
			found = candidate
		}
	}
	if found == "" {
		return "", &bazelRecordError{"output_base_not_found", "could not locate the original Bazel output base. Use doctor --bazel JOB --bazel-search-root PATH for a custom cache without starting Bazel"}
	}
	if recorded != "" && found != recorded || hint != "" && found != hint {
		return "", checkHint
	}
	return found, nil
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
	client, cmdline   string
	lastUse, shutdown time.Time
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

// Match the descriptor to Bazel's actual client record on both sides of
// the read. The caller supplies the descriptor to preserve any fcntl lock.
func readBazelClient(base string, lock *os.File, since startTime, exit time.Time) (string, time.Time, error) {
	held, err := lock.Stat()
	path := filepath.Join(base, "lock")
	info, statErr := os.Lstat(path)
	switch {
	case err != nil || statErr != nil:
		return "", time.Time{}, &clientRecordMismatch{issue: "metadata_unavailable"}
	case !os.SameFile(info, held):
		return "", time.Time{}, &clientRecordMismatch{issue: "file_changed"}
	case !info.Mode().IsRegular():
		return "", time.Time{}, &clientRecordMismatch{issue: "not_regular"}
	case info.Sys().(*syscall.Stat_t).Nlink != 1:
		return "", time.Time{}, &clientRecordMismatch{issue: "unexpected_link_count"}
	case startTimeOf(info.ModTime()).before(since):
		offset := info.ModTime().Sub(time.Unix(since.Sec, int64(since.Usec)*1000)).Milliseconds()
		return "", time.Time{}, &clientRecordMismatch{issue: "before_launch", offsetMS: &offset}
	case info.ModTime().After(exit):
		offset := info.ModTime().Sub(exit).Milliseconds()
		return "", time.Time{}, &clientRecordMismatch{issue: "after_exit", offsetMS: &offset}
	}
	client, ok := readBazelRecord(lock, 4096, exit)
	after, err := os.Lstat(path)
	if !ok || err != nil || !os.SameFile(info, after) || info.Size() != after.Size() ||
		info.ModTime() != after.ModTime() || after.Sys().(*syscall.Stat_t).Nlink != 1 {
		return "", time.Time{}, checkStartupFile
	}
	return client, info.ModTime(), nil
}

func retiredBazelEvidence(spec ports.ProcessSpec, base string, lock *os.File, since startTime) (retiredEvidence, error) {
	var zero retiredEvidence
	exit := spec.ClientExit.At
	client, lastUse, err := readBazelClient(base, lock, since, exit)
	if err != nil {
		return zero, err
	}
	dir := filepath.Join(base, "server")
	server, err := os.Lstat(dir)
	if err != nil || !server.IsDir() || server.Mode().Perm()&0077 != 0 ||
		server.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || server.ModTime().Before(exit) {
		return zero, &bazelRecordError{"retirement_unconfirmed", "no matching Bazel server retirement after client exit"}
	}
	for _, name := range []string{"server.pid.txt", "server_info.rawproto", "command_port", "request_cookie", "response_cookie"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return zero, &bazelRecordError{"server_files_present", "Bazel still has live or incomplete server records"}
		}
	}
	f, err := os.OpenFile(filepath.Join(dir, "cmdline"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return zero, checkArgvRecord
	}
	defer f.Close()
	cmdline, ok := readBazelRecord(f, 256<<10, exit)
	if !ok {
		return zero, checkArgvRecord
	}
	layout, err := bazelServerLayout(spec, strings.Split(cmdline, "\x00"))
	if err != nil {
		return zero, err
	}
	actual, err := filepath.EvalSymlinks(layout.output)
	if err != nil || actual != base || !serverRecordMatches(base, "DO_NOT_BUILD_HERE", layout.workspace) {
		return zero, checkWorkspaceFile
	}
	jobDir, err := filepath.EvalSymlinks(spec.Directory)
	if err != nil || !relatedBazelWorkspace(jobDir, layout.workspace) {
		return zero, &bazelRecordError{"other_workspace", "the retired server belongs to a different workspace in the builder"}
	}
	if !completedBazelClient(client, layout.workspace, exit) {
		return zero, &bazelRecordError{"client_unconfirmed", "the Bazel client record does not confirm a stopped client in this workspace"}
	}
	return retiredEvidence{client, cmdline, lastUse, server.ModTime()}, nil
}

func completedBazelClient(raw, workspace string, exit time.Time) bool {
	record, ok := matchBazelClient(raw, workspace)
	if !ok {
		return false
	}
	owner, err := record.owner(exit)
	return err == nil && owner == nil
}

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
// different process born after this job's client exited.
func (c bazelClientRecord) owner(exit time.Time) (*procInfo, error) {
	p, err := readProc(c.pid)
	if errors.Is(err, errNoProcess) || err == nil && startTimeOf(exit).before(p.Start) {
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
