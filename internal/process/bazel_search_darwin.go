//go:build darwin

package process

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// A wrapper can choose a private output base without ever printing it.
// DO_NOT_BUILD_HERE contains the workspace name. Use it only to nominate
// candidates. Verification still requires the client's lock, server records,
// original launch, builder identity and two matching process observations.
type bazelSearch struct {
	builder, dir  string
	dirs, entries int
	seen          map[string]bool
	paths         []string
}

var (
	searchUnavailable = &bazelRecordError{"search_root_unavailable", "could not open the Bazel search root"}
	searchIncomplete  = &bazelRecordError{"search_incomplete", "could not examine the full Bazel cache. Specify a narrower search root or the exact output base"}
)

func searchBazelBases(ctx context.Context, builder, dir string, roots []string, explicit bool) ([]string, error) {
	s := bazelSearch{builder: builder, dir: dir, seen: make(map[string]bool), dirs: 4096, entries: 32768}
	for _, path := range roots {
		root, err := filepath.EvalSymlinks(path)
		if !explicit && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !filepath.IsAbs(root) || root == "/" {
			return nil, searchUnavailable
		}
		if err := s.walk(ctx, root, 0); err != nil {
			return nil, err
		}
	}
	return s.paths, nil
}

func (s *bazelSearch) walk(ctx context.Context, dir string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.seen[dir] {
		return nil
	}
	if s.dirs == 0 {
		return searchIncomplete
	}
	s.dirs--
	s.seen[dir] = true
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		if depth == 0 {
			return searchUnavailable
		}
		return searchIncomplete
	}
	defer f.Close()
	marker := filepath.Join(dir, "DO_NOT_BUILD_HERE")
	_, err = os.Lstat(marker)
	base := err == nil
	if base {
		if s.matches(marker) {
			s.paths = append(s.paths, dir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return searchIncomplete
	}
	// A user root, its workspace hash and wrapper-specific output bases.
	// Never traverse build products, downloaded dependencies or symlinks.
	if depth >= 5 {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := f.ReadDir(128)
		if err == io.EOF {
			return nil
		}
		if err != nil || len(entries) > s.entries {
			return searchIncomplete
		}
		s.entries -= len(entries)
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			switch name {
			case "install", "cache", "external", "server", "sandbox", "action_cache", "bazel-workers", ".git":
				continue
			case "execroot":
				// Earlier rules_xcodeproj releases nested their own bases
				// here. Never enumerate the execution tree itself.
				nested := filepath.Join(dir, name, "_rules_xcodeproj")
				if info, err := os.Lstat(nested); err == nil && info.IsDir() {
					if err := s.walk(ctx, nested, depth+1); err != nil {
						return err
					}
				} else if err != nil && !errors.Is(err, os.ErrNotExist) {
					return searchIncomplete
				}
				continue
			}
			if base && name != "rules_xcodeproj.noindex" && name != "_rules_xcodeproj" {
				continue
			}
			if err := s.walk(ctx, filepath.Join(dir, name), depth+1); err != nil {
				return err
			}
		}
	}
}

func (s *bazelSearch) matches(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 4096 ||
		info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if actual, err := f.Stat(); err != nil || !os.SameFile(info, actual) {
		return false
	}
	buf := make([]byte, info.Size())
	if _, err := f.ReadAt(buf, 0); err != nil {
		return false
	}
	ws := string(buf)
	return filepath.Clean(ws) == ws && (ws == s.builder || strings.HasPrefix(ws, s.builder+"/")) && relatedBazelWorkspace(s.dir, ws)
}

func relatedBazelWorkspace(jobDir, workspace string) bool {
	return jobDir == workspace || strings.HasPrefix(jobDir, workspace+"/") || strings.HasPrefix(workspace, jobDir+"/")
}
