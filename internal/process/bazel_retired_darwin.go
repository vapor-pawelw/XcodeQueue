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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"xcodequeue/internal/ports"
)

// The JVM removes its live records on idle shutdown. For a successful
// client that needed group cleanup, require the original launch journal,
// a last Bazel client in that job's lifetime and a matching output base.
// The client lock only serializes startup. It cannot certify an idle JVM,
// so checkBazel requires *no* remaining server on either side of this check.
func checkRetiredBazel(ctx context.Context, c clientCompletion, since startTime, rescan func() error) error {
	spec := c.spec
	launch, err := readLaunchRecord(spec.Log)
	if err != nil || launch.locked || launch.identity == nil || *launch.identity != *c.leader {
		return errors.New("could not match the original Bazel job launch")
	}
	tools, err := readEvidence(spec.Log)
	if err != nil || (!slices.Contains(tools, "bazel") && !slices.Contains(tools, "bazelisk")) {
		return errors.New("the original worker did not record a Bazel client. A wrapper alone cannot confirm server activity")
	}
	base, err := retiredBazelBase(spec, since)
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
	if current, err := retiredBazelBase(spec, since); err != nil || current != base {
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

// Look only at the job's own output base, slot and the standard Bazel
// locations for this workspace. Never run 'bazel info' to discover a path.
func retiredBazelBase(spec ports.ProcessSpec, since startTime) (string, error) {
	return locateBazelBase(spec, since, spec.ClientExit.Recheck.BazelOutputBase)
}

func locateBazelBase(spec ports.ProcessSpec, since startTime, supplied string) (string, error) {
	root := bazelBuilderRoot(spec)
	dir, err := filepath.EvalSymlinks(spec.Directory)
	if root == "" || err != nil || dir != root && !strings.HasPrefix(dir, root+"/") {
		return "", checkBuilder
	}
	paths, err := bazelOutputPaths(spec, root, dir, supplied)
	if err != nil {
		return "", err
	}
	var hint string
	if path := supplied; path != "" {
		hint, err = filepath.EvalSymlinks(path)
		if err != nil || hint == "/" {
			return "", &bazelRecordError{"hint_unavailable", "could not resolve the supplied Bazel output base"}
		}
	}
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
			return "", &bazelRecordError{"multiple_output_bases", "multiple Bazel output bases were used in this checkout"}
		}
		found = base
	}
	if found == "" {
		return "", &bazelRecordError{"output_base_not_found", "could not locate the original Bazel output base. For a custom path use --bazel-output-base without starting Bazel"}
	}
	if hint != "" && hint != found {
		return "", &bazelRecordError{"hint_mismatch", "the supplied Bazel output base does not match the recorded job"}
	}
	return found, nil
}

func bazelOutputPaths(spec ports.ProcessSpec, root, dir, supplied string) ([]string, error) {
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
			return nil, &bazelRecordError{"ambiguous_flags", "ambiguous Bazel output path in the recorded command"}
		}
		*dest = value
	}
	if output != "" {
		return []string{output}, nil
	}

	var paths []string
	roots := []string{userRoot}
	if userRoot == "" {
		roots = bazelDefaultRoots()
		for _, path := range []string{spec.BazelOutputBase, supplied} {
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
			return paths, nil
		}
	}
	return nil, checkWorkspace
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
	for _, path := range []string{os.Getenv("XDG_CACHE_HOME"), cache} {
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

func retiredBazelEvidence(spec ports.ProcessSpec, base string, lock *os.File, since startTime) (retiredEvidence, error) {
	var zero retiredEvidence
	exit := spec.ClientExit.At
	held, err := lock.Stat()
	info, statErr := os.Lstat(filepath.Join(base, "lock"))
	if err != nil || statErr != nil || !os.SameFile(info, held) || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 ||
		startTimeOf(info.ModTime()).before(since) || info.ModTime().After(exit) {
		return zero, &bazelRecordError{"later_or_stale_client", "the last Bazel client does not match the original job's time window"}
	}
	client, ok := readBazelRecord(lock, 4096, exit)
	if !ok {
		return zero, checkStartupFile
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
	if err != nil || jobDir != layout.workspace &&
		!strings.HasPrefix(jobDir, layout.workspace+"/") && !strings.HasPrefix(layout.workspace, jobDir+"/") {
		return zero, &bazelRecordError{"other_workspace", "the retired server belongs to a different workspace in the builder"}
	}
	if !retiredClientMatches(client, layout.workspace, exit) {
		return zero, &bazelRecordError{"client_unconfirmed", "the Bazel client record does not confirm a stopped client in this workspace"}
	}
	return retiredEvidence{client, cmdline, info.ModTime(), server.ModTime()}, nil
}

func retiredClientMatches(client, workspace string, exit time.Time) bool {
	// A PID still in use can only be discounted if the kernel reports
	// a different process born after this job's client exited.
	pidLine, rest, _ := strings.Cut(client, "\n")
	pid, err := strconv.ParseInt(strings.TrimPrefix(pidLine, "pid="), 10, 32)
	if err != nil || pid <= 1 || pidLine != "pid="+strconv.FormatInt(pid, 10) {
		return false
	}
	suffix, ok := strings.CutPrefix(rest, "owner=client\ncwd=")
	cwd, _, _ := strings.Cut(suffix, "\n")
	if !ok || !filepath.IsAbs(cwd) || filepath.Clean(cwd) != cwd {
		return false
	}
	physical, err := filepath.EvalSymlinks(cwd)
	if err != nil || physical != workspace && !strings.HasPrefix(physical, workspace+"/") {
		return false
	}
	p, err := readProc(int(pid))
	return errors.Is(err, errNoProcess) || err == nil && startTimeOf(exit).before(p.Start)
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
