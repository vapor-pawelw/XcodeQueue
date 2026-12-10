package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"xcodequeue/internal/model"
)

// RequiredPathsFileName is the optional per-queue LFS path list read by
// StateRequiredPaths from the queue state directory.
const RequiredPathsFileName = "lfs-required-paths"

// StateRequiredPaths is an Options.RequiredPaths implementation that reads
// <StateDir>/lfs-required-paths. Each nonblank line that does not start with
// '#' is one slash-separated, repo-relative path. A missing file selects every
// LFS path of the staged commit. A file with no paths skips the LFS check.
func StateRequiredPaths(ctx context.Context, reg model.Registration, _ model.Job) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file := filepath.Join(reg.Repository.StateDir, RequiredPathsFileName)
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	paths := []string{}
	scanner := bufio.NewScanner(f)
	for line := 1; scanner.Scan(); line++ {
		p := strings.TrimSpace(scanner.Text())
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		if path.IsAbs(p) || path.Clean(p) != p || p == "." || p == ".." || strings.HasPrefix(p, "../") {
			return nil, fmt.Errorf("%s:%d: %q is not a clean repo-relative path", file, line, p)
		}
		paths = append(paths, p)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	return paths, nil
}

// BarrierCheckpoint returns an Options.Checkpoint for deterministic
// integration fixtures. When <dir>/hold-<checkpoint> exists as a job reaches
// that checkpoint, it creates <dir>/reached-<checkpoint>-<jobID> and waits
// until the hold file is removed or the job's context ends, for example by
// cancellation. Without hold files it does nothing.
func BarrierCheckpoint(dir string) func(context.Context, string, Checkpoint) {
	return func(ctx context.Context, jobID string, cp Checkpoint) {
		hold := filepath.Join(dir, "hold-"+string(cp))
		if _, err := os.Stat(hold); err != nil {
			return
		}
		_ = os.WriteFile(filepath.Join(dir, "reached-"+string(cp)+"-"+jobID), nil, 0o600)
		for {
			if _, err := os.Stat(hold); err != nil || sleep(ctx, 10*time.Millisecond) != nil {
				return
			}
		}
	}
}
