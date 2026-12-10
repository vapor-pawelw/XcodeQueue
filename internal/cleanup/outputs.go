package cleanup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"xcodequeue/internal/model"
)

const (
	manifestName  = "cleanup-outputs.json"
	outputRoot    = "cleanup-outputs"
	manifestLimit = 1 << 20
)

type output struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type manifest struct {
	SchemaVersion int      `json:"schema_version"`
	Outputs       []output `json:"outputs"`
}

type candidate struct {
	name string
	info fs.FileInfo
	path string
}

var outputName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

func cleanOutputs(ctx context.Context, reg model.Registration, apply bool) (*Report, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	report := &Report{SchemaVersion: 1, Entries: []Entry{}, Failures: []Failure{}}
	state, err := openState(reg)
	if err != nil {
		return nil, err
	}
	defer state.Close()
	outputs, err := readManifest(state)
	if err != nil {
		return nil, fmt.Errorf("read cleanup inventory %q: %w", filepath.Join(state.Name(), manifestName), err)
	}
	var root *os.Root
	if len(outputs) > 0 {
		root, err = openDirectory(state, outputRoot)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("open owned output directory %q: %w", filepath.Join(state.Name(), outputRoot), err)
		}
	}
	if root == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		report.Applied = apply
		return report, nil
	}
	defer root.Close()

	rootInfo, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	stateInfo, err := state.Stat(".")
	if err != nil {
		return nil, err
	}
	if !sameDevice(stateInfo, rootInfo) {
		return nil, fmt.Errorf("owned output directory %q crosses a filesystem boundary", root.Name())
	}
	children, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(children))
	for _, child := range children {
		names[child.Name()] = true
	}

	var candidates []candidate
	for _, out := range outputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !names[out.Name] {
			continue
		}
		path := filepath.Join(root.Name(), out.Name)
		info, size, err := estimate(ctx, root, rootInfo, out)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil && size > math.MaxInt64-report.EstimatedBytes {
			err = errors.New("total estimated bytes exceed the report limit")
		}
		if err != nil {
			if !apply {
				return nil, fmt.Errorf("inspect cleanup path %q: %w", path, err)
			}
			report.Failures = append(report.Failures, Failure{path, err.Error()})
			continue
		}
		report.EstimatedBytes += size
		report.Entries = append(report.Entries, Entry{path, size, out.Kind})
		candidates = append(candidates, candidate{out.Name, info, path})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Every existing registration failed validation. There is no apply report
	// when cleanup could not get as far as attempting any paths.
	if len(candidates) == 0 && len(report.Failures) != 0 {
		var refusal error
		for _, failure := range report.Failures {
			refusal = errors.Join(refusal, fmt.Errorf("inspect cleanup path %q: %s", failure.Path, failure.Message))
		}
		return nil, refusal
	}
	report.Applied = apply
	if apply {
		for _, target := range candidates {
			if err := removeCandidate(ctx, root, target); err != nil {
				report.Failures = append(report.Failures, Failure{target.path, err.Error()})
			}
		}
	}
	return report, nil
}

func openState(reg model.Registration) (*os.Root, error) {
	statePath := reg.Repository.StateDir
	if !filepath.IsAbs(statePath) || filepath.Clean(statePath) != statePath || filepath.Dir(statePath) == statePath {
		return nil, fmt.Errorf("queue state directory %q must be a canonical absolute path", statePath)
	}
	resolved, err := filepath.EvalSymlinks(statePath)
	if err != nil {
		return nil, err
	}
	if resolved != statePath {
		return nil, fmt.Errorf("queue state path %q resolves to %q; inspect xq doctor", statePath, resolved)
	}
	for _, protected := range []string{reg.Builder.Path, reg.Repository.MainWorktree, reg.Repository.GitCommonDir} {
		if overlaps(statePath, protected) {
			return nil, fmt.Errorf("queue state directory %q overlaps protected path %q", statePath, protected)
		}
	}
	info, err := os.Lstat(statePath)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("queue state path %q must be a real directory", statePath)
	}
	root, err := os.OpenRoot(statePath)
	if err != nil {
		return nil, err
	}
	if err := verifyOpenedDirectory(root, info); err != nil {
		return nil, err
	}
	return root, nil
}

func overlaps(a, b string) bool {
	// Also reject overlap on case-insensitive macOS volumes.
	a, b = strings.ToLower(a), strings.ToLower(b)
	within := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return filepath.IsAbs(b) && (within(a, b) || within(b, a))
}

func openDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("expected a real directory, with no symbolic link")
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if err := verifyOpenedDirectory(root, info); err != nil {
		return nil, err
	}
	return root, nil
}

func verifyOpenedDirectory(root *os.Root, expected fs.FileInfo) error {
	actual, err := root.Stat(".")
	if err == nil && !os.SameFile(expected, actual) {
		err = fmt.Errorf("directory %q changed while opening it", root.Name())
	}
	if err != nil {
		root.Close()
	}
	return err
}

func readManifest(state *os.Root) ([]output, error) {
	info, err := state.Lstat(manifestName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular inventory file")
	}
	file, err := state.OpenFile(manifestName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, actual) {
		return nil, errors.New("inventory changed while opening it; retry cleanup")
	}
	data, err := io.ReadAll(io.LimitReader(file, manifestLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > manifestLimit {
		return nil, errors.New("inventory exceeds the size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var m manifest
	if err := decoder.Decode(&m); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("inventory must contain exactly one JSON object")
	}
	if m.SchemaVersion != 1 || m.Outputs == nil {
		return nil, errors.New("expected schema version 1 and an outputs array")
	}
	seen := make(map[string]bool, len(m.Outputs))
	for _, out := range m.Outputs {
		name := strings.ToLower(out.Name)
		if !outputName.MatchString(out.Name) || seen[name] {
			return nil, fmt.Errorf("invalid or duplicate output name %q; use a single directory or file name", out.Name)
		}
		seen[name] = true
		switch out.Kind {
		case "artifact", "derived_data", "output_directory":
		default:
			return nil, fmt.Errorf("unknown output kind %q for %q", out.Kind, out.Name)
		}
	}
	slices.SortFunc(m.Outputs, func(a, b output) int { return strings.Compare(a.Name, b.Name) })
	return m.Outputs, nil
}

func estimate(ctx context.Context, root *os.Root, rootInfo fs.FileInfo, out output) (fs.FileInfo, int64, error) {
	info, err := root.Lstat(out.Name)
	if err != nil {
		return nil, 0, err
	}
	if !info.IsDir() && !(out.Kind == "artifact" && info.Mode().IsRegular()) {
		return nil, 0, errors.New("output must be a real directory or a regular artifact file")
	}
	var size int64
	err = fs.WalkDir(root.FS(), out.Name, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.EqualFold(entry.Name(), ".git") {
			return fmt.Errorf("%q contains Git metadata", path)
		}
		child, err := entry.Info()
		if err != nil {
			return err
		}
		if !sameDevice(child, rootInfo) {
			return fmt.Errorf("%q crosses a filesystem boundary", path)
		}
		if child.Mode().IsRegular() {
			if child.Size() > math.MaxInt64-size {
				return errors.New("estimated bytes exceed the report limit")
			}
			size += child.Size()
		}
		return nil
	})
	// A missing child after the walk started means the estimate was incomplete.
	if err != nil {
		return nil, 0, fmt.Errorf("estimate %q: %v", out.Name, err)
	}
	return info, size, nil
}

func sameDevice(a, b fs.FileInfo) bool {
	return a.Sys().(*syscall.Stat_t).Dev == b.Sys().(*syscall.Stat_t).Dev
}

func removeCandidate(ctx context.Context, root *os.Root, target candidate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := root.Lstat(target.name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(target.info, info) {
		return errors.New("output changed after inspection; rerun cleanup")
	}
	// The relative name is one component. RemoveAll removes descendant links
	// themselves and never descends into their targets.
	return root.RemoveAll(target.name)
}
