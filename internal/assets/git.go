package assets

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

func git(ctx context.Context, builder string, args ...string) *exec.Cmd {
	prefix := []string{"--git-dir=" + filepath.Join(builder, ".git"), "--work-tree=" + builder}
	cmd := exec.CommandContext(ctx, "git", append(prefix, args...)...)
	cmd.Dir = builder
	for _, entry := range cmd.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	// In a partial clone, reading a Git blob can otherwise contact a promisor remote.
	cmd.Env = append(cmd.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_NO_REPLACE_OBJECTS=1")
	// Asset discovery uses literal repository paths regardless of the starting shell.
	// In particular, --literal-pathspecs cannot be combined with GIT_GLOB_PATHSPECS=1.
	cmd.Env = append(cmd.Env, "GIT_LITERAL_PATHSPECS=0", "GIT_GLOB_PATHSPECS=0",
		"GIT_NOGLOB_PATHSPECS=0", "GIT_ICASE_PATHSPECS=0")
	return cmd
}

func verifyCheckout(ctx context.Context, builder, commonDir, commit string) error {
	if !filepath.IsAbs(builder) || !filepath.IsAbs(commonDir) {
		return errors.New("asset preflight requires registered absolute Git and builder paths")
	}
	if (len(commit) != 40 && len(commit) != 64) || !lowerHex(commit) {
		return errors.New("asset preflight requires a full Git commit ID")
	}
	if err := verifyCommonDirectory(ctx, builder, commonDir); err != nil {
		return err
	}
	head, err := git(ctx, builder, "rev-parse", "HEAD", "--symbolic-full-name", "HEAD").Output()
	if err != nil {
		return fmt.Errorf("inspect staged HEAD: %w", err)
	}
	if string(head) != commit+"\nHEAD\n" {
		return fmt.Errorf("builder HEAD is not detached at %s", commit)
	}
	return nil
}

func verifyCommonDirectory(ctx context.Context, builder, commonDir string) error {
	actual, err := git(ctx, builder, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return fmt.Errorf("resolve builder Git common directory: %w", err)
	}
	actualDir, err := os.Stat(strings.TrimSuffix(string(actual), "\n"))
	if err != nil {
		return fmt.Errorf("inspect builder Git common directory: %w", err)
	}
	registeredDir, err := os.Stat(commonDir)
	if err != nil {
		return fmt.Errorf("inspect registered Git common directory: %w", err)
	}
	if !os.SameFile(actualDir, registeredDir) {
		return errors.New("builder Git common directory differs from the registration")
	}
	return nil
}

func cacheObjectDir(ctx context.Context, builder, commonDir string) (string, error) {
	raw, err := git(ctx, builder, "config", "--null", "--get", "lfs.storage").Output()
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1 || len(exit.Stderr) > 0) {
		return "", fmt.Errorf("read lfs.storage: %w", err)
	}
	dir := strings.TrimSuffix(string(raw), "\x00")
	if dir == "" {
		dir = "lfs"
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(commonDir, dir)
	}
	return filepath.Join(dir, "objects"), nil
}

type treeBlob struct {
	path       string
	oid        string
	size       int
	executable bool
}

func commitPointers(ctx context.Context, builder, commit string, required []string) ([]pointer, error) {
	explicit := make(map[string]bool, len(required))
	pathBytes := 0
	for _, name := range required {
		if !validPath(name) {
			return nil, fmt.Errorf("invalid required LFS path %q", name)
		}
		explicit[name] = true
		pathBytes += len(name) + 1
	}
	if required != nil && len(explicit) == 0 {
		return nil, nil
	}

	args := []string{"ls-tree", "-r", "-l", "-z", commit}
	// Git checks pathspecs during tree traversal. Bound their number and total
	// argv size; large selections use one tree walk with hash-map membership.
	const maxPathspecs, maxPathspecBytes = 64, 16 << 10
	if required != nil && len(required) <= maxPathspecs && pathBytes <= maxPathspecBytes {
		args = append([]string{"--literal-pathspecs"}, args...)
		args = append(args, "--")
		args = append(args, required...)
	}
	raw, err := git(ctx, builder, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("list staged tree: %w", err)
	}
	var blobs []treeBlob
	for record := range strings.SplitSeq(string(raw), "\x00") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if record == "" {
			continue
		}
		meta, name, ok := strings.Cut(record, "\t")
		if !ok {
			return nil, errors.New("malformed staged tree entry")
		}
		if required != nil && !explicit[name] {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 4 {
			return nil, errors.New("malformed staged tree entry")
		}
		if fields[0] != "100644" && fields[0] != "100755" {
			continue
		}
		size, err := strconv.Atoi(fields[3])
		if err != nil {
			return nil, fmt.Errorf("read staged blob size for %q: %w", name, err)
		}
		if size > 0 && size < pointerLimit {
			blobs = append(blobs, treeBlob{path: name, oid: fields[2], size: size, executable: fields[0] == "100755"})
		}
	}
	pointers, err := readPointers(ctx, builder, blobs)
	if err != nil {
		return nil, err
	}
	for _, pointer := range pointers {
		delete(explicit, pointer.path)
	}
	for _, name := range required {
		if explicit[name] {
			return nil, fmt.Errorf("required LFS path %q has no pointer in the staged commit", name)
		}
	}
	return pointers, nil
}

func validPath(name string) bool {
	if name == "." || path.Clean(name) != name || !filepath.IsLocal(name) || strings.ContainsRune(name, 0) {
		return false
	}
	for component := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(component, ".git") {
			return false
		}
	}
	return true
}

func readPointers(ctx context.Context, builder string, blobs []treeBlob) ([]pointer, error) {
	if len(blobs) == 0 {
		return nil, nil
	}
	var input strings.Builder
	for _, blob := range blobs {
		input.WriteString(blob.oid)
		input.WriteByte('\n')
	}
	cmd := git(ctx, builder, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(input.String())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open staged blob stream: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start staged blob reader: %w", err)
	}
	defer func() {
		// Also closes the stream and reaps Git when parsing stops early.
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	reader := bufio.NewReader(stdout)
	var pointers []pointer
	for _, blob := range blobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pointer, found, err := readPointer(reader, blob)
		if err != nil {
			return nil, fmt.Errorf("inspect staged blob %q: %w", blob.path, err)
		}
		if found {
			pointers = append(pointers, pointer)
		}
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		return nil, errors.New("unexpected data at the end of the staged blob stream")
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("read staged blobs: %w", err)
	}
	return pointers, nil
}

func readPointer(reader *bufio.Reader, blob treeBlob) (pointer, bool, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return pointer{}, false, err
	}
	if header != fmt.Sprintf("%s blob %d\n", blob.oid, blob.size) {
		return pointer{}, false, errors.New("unexpected Git blob header")
	}
	data := make([]byte, blob.size+1)
	if _, err := io.ReadFull(reader, data); err != nil {
		return pointer{}, false, err
	}
	if data[blob.size] != '\n' {
		return pointer{}, false, errors.New("missing Git blob delimiter")
	}
	p, found, err := parsePointer(data[:blob.size])
	p.path = blob.path
	p.executable = blob.executable
	return p, found, err
}
