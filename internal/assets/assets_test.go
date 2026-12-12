package assets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

const vendorPath = "Vendor/asset.bin"

func TestNonLFSRepo(t *testing.T) {
	request := stagedRepo(t, map[string][]byte{"README": []byte("ordinary source\n")})
	diagnostics, err := (Materializer{}).Materialize(t.Context(), request)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("plain repository: %v, %v", diagnostics, err)
	}
}

func TestMaterializeFromSharedCache(t *testing.T) {
	raw, payload := vendorFixture(t)
	request := stagedRepo(t, map[string][]byte{vendorPath: raw})
	builder := request.Registration.Builder.Path
	filename := filepath.Join(builder, vendorPath)
	if err := os.Chmod(filename, 0755); err != nil {
		t.Fatal(err)
	}
	cache := seedCache(t, request, "lfs", raw, payload)

	diagnostics, err := (Materializer{}).Materialize(t.Context(), request)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("cached payload: %v, %v", diagnostics, err)
	}
	assertFile(t, filename, payload)
	assertFile(t, cache, payload)
	assertFile(t, filepath.Join(request.Registration.Repository.MainWorktree, vendorPath), raw)
	if got := stat(t, filename).Mode().Perm(); got != 0755 {
		t.Fatalf("payload mode = %o, want 755", got)
	}
	if got := runGit(t, builder, "show", ":"+vendorPath); got != string(raw) {
		t.Fatalf("index content changed to %q", got)
	}
}

func TestMissingAndInvalidObjects(t *testing.T) {
	raw, payload := vendorFixture(t)
	other := pointerFor([]byte("another asset\n"))
	request := stagedRepo(t, map[string][]byte{
		vendorPath: raw, "Vendor/missing.bin": other,
	})
	builder := request.Registration.Builder.Path
	bad := bytes.Repeat([]byte{'x'}, len(payload))
	seedCache(t, request, "lfs", raw, bad)

	diagnostics, err := (Materializer{}).Materialize(t.Context(), request)
	if !errors.Is(err, ports.ErrAssetsMissing) || len(diagnostics) != 2 {
		t.Fatalf("unavailable payloads: %v, %v", diagnostics, err)
	}
	for i, expected := range []struct {
		path, code string
		pointer    []byte
	}{
		{vendorPath, "invalid_lfs_object", raw},
		{"Vendor/missing.bin", "missing_lfs_object", other},
	} {
		d := diagnostics[i]
		if d.Path != expected.path || d.Code != expected.code ||
			d.ObjectID != fixturePointer(t, expected.pointer).oid || !strings.Contains(d.Hint, "fetch") {
			t.Errorf("diagnostic for %s = %+v", expected.path, d)
		}
		assertFile(t, filepath.Join(builder, expected.path), expected.pointer)
	}
	assertNoTemporaryFiles(t, filepath.Join(builder, "Vendor"))
}

func TestExistingMatchingPayload(t *testing.T) {
	raw, payload := vendorFixture(t)
	request := stagedRepo(t, map[string][]byte{vendorPath: raw})
	filename := filepath.Join(request.Registration.Builder.Path, vendorPath)
	write(t, filename, payload)
	before := stat(t, filename)

	diagnostics, err := (Materializer{}).Materialize(t.Context(), request)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("matching payload with no cache: %v, %v", diagnostics, err)
	}
	after := stat(t, filename)
	if !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
		t.Fatal("matching payload was rewritten")
	}
}

func TestExplicitPathsAndCustomStorage(t *testing.T) {
	raw, payload := vendorFixture(t)
	selected := "Vendor/-asset [1]\twith space.bin"
	magic := ":(glob)asset.bin"
	request := stagedRepo(t, map[string][]byte{selected: raw, magic: raw, vendorPath: raw})
	builder := request.Registration.Builder.Path
	runGit(t, builder, "config", "lfs.storage", "shared-lfs")
	seedCache(t, request, "shared-lfs", raw, payload)
	t.Setenv("GIT_GLOB_PATHSPECS", "1")

	request.RequiredPaths = []string{}
	if _, err := (Materializer{}).Materialize(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(builder, selected), raw)

	request.RequiredPaths = []string{selected, selected, magic}
	if _, err := (Materializer{}).Materialize(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(builder, selected), payload)
	assertFile(t, filepath.Join(builder, magic), payload)
	assertFile(t, filepath.Join(builder, vendorPath), raw)

	checkout := request.Registration.Builder
	checkout.GitCommonDir = request.Registration.Repository.GitCommonDir
	if err := RestorePointers(t.Context(), checkout, request.Commit, []string{selected, magic}); err != nil {
		t.Fatal(err)
	}
	assertFile(t, filepath.Join(builder, selected), raw)
	assertFile(t, filepath.Join(builder, magic), raw)

	for _, name := range []string{"Vendor", "Vendor/*.bin", "Vendor/absent.bin", "../outside.bin"} {
		request.RequiredPaths = []string{name}
		if _, err := (Materializer{}).Materialize(t.Context(), request); err == nil {
			t.Errorf("invalid required path %q passed", name)
		}
	}
}

func TestConcurrentMaterializationRetainsIndependentCache(t *testing.T) {
	raw, payload := vendorFixture(t)
	first := stagedRepo(t, map[string][]byte{vendorPath: raw})
	cache := seedCache(t, first, "lfs", raw, payload)
	second := first
	second.Registration.Builder.Path = filepath.Join(t.TempDir(), "builder")
	runGit(t, first.Registration.Repository.MainWorktree, "worktree", "add", "--detach",
		second.Registration.Builder.Path, first.Commit)

	results := make(chan error, 2)
	for _, request := range []ports.AssetRequest{first, second} {
		go func() {
			_, err := (Materializer{}).Materialize(t.Context(), request)
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	firstPath := filepath.Join(first.Registration.Builder.Path, vendorPath)
	secondPath := filepath.Join(second.Registration.Builder.Path, vendorPath)
	assertFile(t, firstPath, payload)
	assertFile(t, secondPath, payload)
	write(t, firstPath, []byte("edited by build"))
	assertFile(t, cache, payload)
	assertFile(t, secondPath, payload)
}

func TestPreserveModifiedStagedPath(t *testing.T) {
	raw, payload := vendorFixture(t)
	request := stagedRepo(t, map[string][]byte{vendorPath: raw})
	seedCache(t, request, "lfs", raw, payload)
	name := filepath.Join(request.Registration.Builder.Path, vendorPath)
	modified := bytes.Repeat([]byte{'u'}, len(payload))
	write(t, name, modified)
	if _, err := (Materializer{}).Materialize(t.Context(), request); err == nil {
		t.Fatal("modified file passed asset preflight")
	}
	assertFile(t, name, modified)
}

func TestRejectNestedPointerPayload(t *testing.T) {
	payload, _ := vendorFixture(t)
	raw := pointerFor(payload)
	request := stagedRepo(t, map[string][]byte{vendorPath: raw})
	seedCache(t, request, "lfs", raw, payload)

	diagnostics, err := (Materializer{}).Materialize(t.Context(), request)
	if !errors.Is(err, ports.ErrAssetsMissing) || len(diagnostics) != 1 || diagnostics[0].Code != "invalid_lfs_object" {
		t.Fatalf("cached pointer treated as payload: %v, %v", diagnostics, err)
	}
	assertFile(t, filepath.Join(request.Registration.Builder.Path, vendorPath), raw)
}

func TestRejectAttachedCheckout(t *testing.T) {
	raw, payload := vendorFixture(t)
	request := stagedRepo(t, map[string][]byte{vendorPath: raw})
	seedCache(t, request, "lfs", raw, payload)
	request.Registration.Builder = model.Builder{
		Mode: model.BuilderMain,
		Path: request.Registration.Repository.MainWorktree,
	}
	if _, err := (Materializer{}).Materialize(t.Context(), request); err == nil {
		t.Fatal("attached checkout passed asset preflight")
	}
	assertFile(t, filepath.Join(request.Registration.Builder.Path, vendorPath), raw)
}

func TestCancellationDuringMaterialization(t *testing.T) {
	payload := bytes.Repeat([]byte("offline data\n"), 16384)
	raw := pointerFor(payload)
	const missing = "Vendor/0-missing.bin"
	request := stagedRepo(t, map[string][]byte{missing: pointerFor([]byte("missing")), vendorPath: raw})
	bindAssetBuilder(t, &request, 0)
	seedCache(t, request, "lfs", raw, payload)
	dir := filepath.Join(request.Registration.Builder.Path, "Vendor")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = duringCopy{Context: ctx, onWrite: cancel, dir: dir}
	diags, err := (Materializer{}).Materialize(ctx, request)
	if err != context.Canceled || len(diags) != 1 || diags[0].Path != missing {
		t.Fatalf("mid-copy cancellation returned %v, %v", diags, err)
	}
	if err := checkoutlock.VerifyIdle(t.Context(), request.Registration.Builder); err != nil {
		t.Fatalf("lock after cancellation: %v", err)
	}
	assertFile(t, filepath.Join(dir, "asset.bin"), raw)
	assertNoTemporaryFiles(t, dir)
}

func TestRecheckPointerAfterCopy(t *testing.T) {
	payload := bytes.Repeat([]byte("offline data\n"), 16384)
	raw := pointerFor(payload)
	request := stagedRepo(t, map[string][]byte{vendorPath: raw})
	seedCache(t, request, "lfs", raw, payload)
	name := filepath.Join(request.Registration.Builder.Path, vendorPath)
	modified := bytes.Repeat([]byte{'x'}, len(raw))
	var once sync.Once
	ctx := duringCopy{Context: t.Context(), dir: filepath.Dir(name), onWrite: func() {
		once.Do(func() { write(t, name, modified) })
	}}
	if _, err := (Materializer{}).Materialize(ctx, request); err == nil {
		t.Fatal("materialization overwrote a file modified during the copy")
	}
	assertFile(t, name, modified)
	assertNoTemporaryFiles(t, filepath.Dir(name))
}

// Invoke onWrite only after at least one chunk of the copy was written.
type duringCopy struct {
	context.Context
	onWrite func()
	dir     string
}

func (c duringCopy) Err() error {
	matches, _ := filepath.Glob(filepath.Join(c.dir, ".xq-lfs-*"))
	for _, name := range matches {
		if info, err := os.Stat(name); err == nil && info.Size() > 0 {
			c.onWrite()
		}
	}
	return c.Context.Err()
}

func TestGitStatusAfterMaterialization(t *testing.T) {
	raw, payload := vendorFixture(t)
	request := stagedRepo(t, map[string][]byte{vendorPath: raw})
	seedCache(t, request, "lfs", raw, payload)
	builder := request.Registration.Builder.Path
	if _, err := (Materializer{}).Materialize(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	status := []string{"status", "--porcelain=v1", "--untracked-files=no"}
	if got := runGit(t, builder, status...); got != " M "+vendorPath+"\n" {
		t.Fatalf("status without clean filter = %q", got)
	}
	// This fixture clean filter maps only the expected payload to its committed pointer.
	filter := filepath.Join(t.TempDir(), "clean")
	write(t, filter, []byte(`#!/bin/sh
set -eu
input=$(mktemp)
trap 'rm -f "$input"' EXIT
cat >"$input"
if cmp -s "$input" "$1"; then
    cat "$2"
else
    cat "$input"
fi
`))
	dir, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	pointerFile := filepath.Join(t.TempDir(), "vendor.pointer")
	write(t, pointerFile, raw)
	runGit(t, builder, "config", "filter.lfs.clean", "sh "+shellQuote(filter)+" "+
		shellQuote(filepath.Join(dir, "vendor.payload"))+" "+shellQuote(pointerFile))
	runGit(t, builder, "config", "filter.lfs.required", "true")
	if got, want := runGit(t, builder, "hash-object", "--path="+vendorPath, vendorPath),
		runGit(t, builder, "rev-parse", ":"+vendorPath); got != want {
		t.Fatalf("cleaned payload Git hash = %q, want %q", got, want)
	}
	t.Logf("status after enabling clean filter: %q", runGit(t, builder, status...))
	// Diagnose Git's stat cache in this fixture. A production index update can
	// stage an unrelated file edit if the content changes before Git reads it.
	runGit(t, builder, "update-index", "--", vendorPath)
	if got := runGit(t, builder, status...); got != "" {
		t.Fatalf("status after refreshing index with clean filter = %q", got)
	}
	write(t, filepath.Join(builder, vendorPath), []byte("unrelated edit\n"))
	if got := runGit(t, builder, status...); got != " M "+vendorPath+"\n" {
		t.Fatalf("status for an edited payload = %q", got)
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func stagedRepo(t testing.TB, files map[string][]byte) ports.AssetRequest {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "no-global-config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo, builder := filepath.Join(root, "repo"), filepath.Join(root, "builder")
	if err := os.Mkdir(repo, 0755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "--initial-branch=main")
	write(t, filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=lfs diff=lfs merge=lfs -text\n"))
	for name, data := range files {
		write(t, filepath.Join(repo, name), data)
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "-c", "user.name=Asset Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Stage fixture")
	commit := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	runGit(t, repo, "worktree", "add", "--detach", builder, commit)
	return ports.AssetRequest{
		Registration: model.Registration{
			Repository: model.Repository{GitCommonDir: filepath.Join(repo, ".git"), MainWorktree: repo},
			Builder:    model.Builder{Mode: model.BuilderDedicated, Path: builder},
		},
		Commit: commit,
	}
}

func runGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("git %v: %s (%v)", args, exit.Stderr, err)
		}
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

func vendorFixture(t *testing.T) (raw, payload []byte) {
	t.Helper()
	payload = read(t, "testdata/vendor.payload")
	// Generate the actual pointer in the scratch repository only.
	raw = []byte("version https://git-lfs.github.com/spec/v1\n" +
		"oid sha256:b80f5264f85e1c5a034d17ecdded083e806a757df4395011648464e8d891438d\n" +
		"size 23\n")
	if !bytes.Equal(raw, pointerFor(payload)) {
		t.Fatal("stock pointer and payload do not match")
	}
	return raw, payload
}

func pointerFor(payload []byte) []byte {
	return fmt.Appendf(nil, "version https://git-lfs.github.com/spec/v1\noid sha256:%x\nsize %d\n",
		sha256.Sum256(payload), len(payload))
}

func fixturePointer(t *testing.T, raw []byte) pointer {
	t.Helper()
	p, found, err := parsePointer(raw)
	if !found || err != nil {
		t.Fatalf("fixture pointer was not parsed: %v", err)
	}
	return p
}

func seedCache(t *testing.T, request ports.AssetRequest, storage string, raw, payload []byte) string {
	t.Helper()
	oid := fixturePointer(t, raw).oid
	name := filepath.Join(request.Registration.Repository.GitCommonDir, storage, "objects", oid[:2], oid[2:4], oid)
	write(t, name, payload)
	return name
}

func assertNoTemporaryFiles(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".xq-lfs-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("unexpected materialization files %v (%v)", matches, err)
	}
}

func assertFile(t *testing.T, name string, want []byte) {
	t.Helper()
	if got := read(t, name); !bytes.Equal(got, want) {
		t.Fatalf("%s = %q, want %q", name, got, want)
	}
}

func read(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func write(t testing.TB, name string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, data, 0644); err != nil {
		t.Fatal(err)
	}
}

func stat(t *testing.T, name string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	return info
}
