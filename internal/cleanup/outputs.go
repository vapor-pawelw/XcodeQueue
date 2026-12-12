package cleanup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"xcodequeue/internal/fileid"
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

type registeredOutput struct {
	output
	Owner *slotOwner // Only automatically registered pool outputs need a receipt.
}

type candidate struct {
	registeredOutput
	info fs.FileInfo
	path string
}

var outputName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)

func cleanOutputs(ctx context.Context, snapshot model.QueueSnapshot, bindings checkoutBindings, apply bool, ifPreview string) (*Report, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	report := &Report{SchemaVersion: 1, Entries: []Entry{}, Failures: []Failure{}}
	state, err := openState(snapshot.Registration)
	if err != nil {
		return nil, err
	}
	defer state.Close()
	outputs, err := registeredOutputs(state, snapshot)
	if err != nil {
		return nil, err
	}
	// Scope even an empty preview to this registration and inventory. Keep
	// active leases, job history and unrelated files out of the digest.
	digest := sha256.New()
	stateInfo, err := state.Stat(".")
	if err != nil {
		return nil, err
	}
	stateID, err := fileid.Of(stateInfo)
	if err != nil {
		return nil, err
	}
	if err := json.NewEncoder(digest).Encode([]any{
		"xq-clean-v2", snapshot.Registration, snapshot.Slots, bindings, stateID, outputs,
	}); err != nil {
		return nil, err
	}
	var root *os.Root
	var candidates []candidate
	if len(outputs) > 0 {
		root, err = openDirectory(state, outputRoot)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("open owned output directory %q: %w", filepath.Join(state.Name(), outputRoot), err)
		}
	}
	if root != nil {
		defer root.Close()
		// Only a direct, unguarded apply may skip a path that failed
		// inspection and proceed with the remaining valid candidates.
		allowPartial := apply && ifPreview == ""
		candidates, err = inspectOutputs(ctx, root, outputs, report, digest, allowPartial)
		if err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(digest.Sum(nil))
	if !apply {
		report.PreviewToken = token
		return report, nil
	}
	if ifPreview != "" {
		if ifPreview != token {
			return nil, denied("cleanup preview changed. No files were removed. Run xq clean --json and review the new preview")
		}
		if err := verifyPlan(state, root, snapshot, outputs, candidates); err != nil {
			return nil, fmt.Errorf("cleanup preview changed. Review a new preview: %w", err)
		}
	}
	// A large output walk can outlast the initial checkout verification.
	current, err := captureCheckouts(snapshot)
	if err != nil {
		return nil, denied(fmt.Sprintf("recheck builder identity: %v", err))
	}
	if current != bindings {
		return nil, denied("checkout or repository changed during inspection. Review a new cleanup preview")
	}
	report.Applied = true
	for _, target := range candidates {
		if err := removeCandidate(ctx, root, target); err != nil {
			report.Failures = append(report.Failures, Failure{target.path, err.Error()})
		}
	}
	return report, nil
}

// A scan of later outputs may take time. Ensure the open directories still
// have their reviewed paths and check the whole allowlist before any removal.
func verifyPlan(state, root *os.Root, snapshot model.QueueSnapshot, outputs []registeredOutput, candidates []candidate) error {
	for _, dir := range []*os.Root{state, root} {
		if dir == nil {
			continue
		}
		current, err := os.Lstat(dir.Name())
		if err != nil {
			return err
		}
		opened, err := dir.Stat(".")
		if err != nil {
			return err
		}
		if !os.SameFile(opened, current) {
			return fmt.Errorf("directory changed at %q", dir.Name())
		}
	}
	current, err := registeredOutputs(state, snapshot)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(outputs, current) {
		return errors.New("the cleanup inventory changed during inspection")
	}
	for _, target := range candidates {
		if err := target.verify(root); err != nil {
			return fmt.Errorf("recheck %q: %w", target.path, err)
		}
	}
	return nil
}

func registeredOutputs(state *os.Root, snapshot model.QueueSnapshot) ([]registeredOutput, error) {
	explicit, err := readManifest(state)
	if err != nil {
		return nil, fmt.Errorf("read cleanup inventory %q: %w", filepath.Join(state.Name(), manifestName), err)
	}
	outputs := make([]registeredOutput, 0, len(explicit)+len(snapshot.Slots))
	for _, out := range explicit {
		outputs = append(outputs, registeredOutput{output: out})
	}
	for i := range snapshot.Slots {
		name := model.SlotID(i)
		// Explicit entries keep their kind and ownership semantics. Avoid
		// aliases even on case-insensitive volumes.
		if slices.ContainsFunc(explicit, func(out output) bool { return strings.EqualFold(name, out.Name) }) {
			continue
		}
		owner, err := readOwner(state, snapshot.Registration.Repository.ID, name)
		if err != nil {
			return nil, err
		}
		if owner != nil {
			outputs = append(outputs, registeredOutput{output: output{name, "output_directory"}, Owner: owner})
		}
	}
	slices.SortFunc(outputs, func(a, b registeredOutput) int { return strings.Compare(a.Name, b.Name) })
	return outputs, nil
}

func inspectOutputs(ctx context.Context, root *os.Root, outputs []registeredOutput, report *Report, digest hash.Hash, allowPartial bool) ([]candidate, error) {
	rootInfo, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	rootID, err := fileid.Of(rootInfo)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(digest, "root %d %d\n", rootID.Device, rootID.Inode)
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
		info, err := root.Lstat(out.Name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if out.Owner != nil && err == nil {
			var matches bool
			matches, err = out.Owner.matches(root, info)
			if err == nil && !matches {
				continue // A replacement is not an output we created.
			}
		}
		target := candidate{out, info, path}
		var size int64
		if err == nil {
			size, err = estimate(ctx, root, rootInfo, target, digest)
		}
		if err == nil && size > math.MaxInt64-report.EstimatedBytes {
			err = errors.New("total estimated bytes exceed the report limit")
		}
		if err != nil {
			if !allowPartial {
				return nil, fmt.Errorf("inspect cleanup path %q: %w", path, err)
			}
			report.Failures = append(report.Failures, Failure{path, err.Error()})
			continue
		}
		report.EstimatedBytes += size
		report.Entries = append(report.Entries, Entry{path, size, out.Kind})
		candidates = append(candidates, target)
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
	return candidates, nil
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
	parentInfo, err := parent.Stat(".")
	if err != nil {
		return nil, err
	}
	if !sameDevice(parentInfo, info) {
		return nil, fmt.Errorf("%q crosses a filesystem boundary", name)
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

func readInventory[T any](state *os.Root, name string) (*T, error) {
	info, err := state.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular inventory file")
	}
	file, err := state.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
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
	var record T
	if err := decoder.Decode(&record); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("inventory must contain exactly one JSON object")
	}
	return &record, nil
}

func readManifest(state *os.Root) ([]output, error) {
	m, err := readInventory[manifest](state, manifestName)
	if err != nil || m == nil {
		return nil, err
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
	return m.Outputs, nil
}

func estimate(ctx context.Context, root *os.Root, rootInfo fs.FileInfo, out candidate, digest hash.Hash) (int64, error) {
	if !out.info.IsDir() && !(out.Kind == "artifact" && out.info.Mode().IsRegular()) {
		return 0, errors.New("output must be a real directory or a regular artifact file")
	}
	var size int64
	err := fs.WalkDir(root.FS(), out.Name, func(path string, entry fs.DirEntry, err error) error {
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
		if path == out.Name && !os.SameFile(out.info, child) {
			return errors.New("output changed during inspection; rerun cleanup")
		}
		id, err := fileid.Of(child)
		if err != nil {
			return err
		}
		// WalkDir visits paths in lexical order. Quote raw path bytes to
		// distinguish even names containing newlines or invalid UTF-8.
		fmt.Fprintf(digest, "%q %d %d %d %d %d\n", path, id.Device, id.Inode, child.Mode(), child.Size(), child.ModTime().UnixNano())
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
		return 0, fmt.Errorf("estimate %q: %w", out.Name, err)
	}
	return size, nil
}

func sameDevice(a, b fs.FileInfo) bool {
	return a.Sys().(*syscall.Stat_t).Dev == b.Sys().(*syscall.Stat_t).Dev
}

func (target candidate) verify(root *os.Root) error {
	info, err := root.Lstat(target.Name)
	if err != nil {
		return err
	}
	if !os.SameFile(target.info, info) || target.info.Mode() != info.Mode() ||
		target.info.Size() != info.Size() || !target.info.ModTime().Equal(info.ModTime()) {
		return errors.New("output changed after inspection; rerun cleanup")
	}
	if target.Owner != nil {
		matches, err := target.Owner.matches(root, info)
		if err != nil {
			return err
		}
		if !matches {
			return errors.New("slot ownership changed after inspection; rerun cleanup")
		}
	}
	return nil
}

func removeCandidate(ctx context.Context, root *os.Root, target candidate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := target.verify(root); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if target.Owner != nil {
		return removeSlot(ctx, root, target)
	}
	// The relative name is one component. RemoveAll removes descendant links
	// themselves and never descends into their targets.
	return root.RemoveAll(target.Name)
}
