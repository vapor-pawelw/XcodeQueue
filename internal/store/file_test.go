package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestFailureBeforeReplaceKeepsLastState(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	before := readFile(t, s.StatePath())
	snapBefore := mustSnapshot(t, s)

	injected := errors.New("disk full")
	s.hooks.beforeReplace = func() error { return injected }
	_, err := s.Enqueue(ctx, "job-02", request("two"), at(1))
	if !errors.Is(err, injected) || errors.Is(err, ports.ErrCommitUncertain) {
		t.Fatalf("enqueue error = %v", err)
	}
	_, err = s.Pause(ctx, true, at(1))
	if !errors.Is(err, injected) {
		t.Fatalf("pause error = %v", err)
	}

	if after := readFile(t, s.StatePath()); !bytes.Equal(before, after) {
		t.Fatal("state file changed after a failed write")
	}
	reader := newStoreAt(t, s.Dir())
	if snap := mustSnapshot(t, reader); snap.Paused || len(snap.Jobs) != len(snapBefore.Jobs) {
		t.Fatalf("last successful state not readable: %+v", snap)
	}
	entries, err := os.ReadDir(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}

	s.hooks.beforeReplace = nil
	adm, err := s.Enqueue(ctx, "job-02", request("two"), at(2))
	if err != nil || adm.Job.Sequence != 2 {
		t.Fatalf("enqueue after recovery = %+v, %v", adm, err)
	}
}

func TestFailureAfterReplaceIsUncertain(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	s.hooks.afterReplace = func() error { return errors.New("fsync failed") }
	_, err := s.Enqueue(ctx, "job-01", request("one"), at(0))
	wantErr(t, err, ports.ErrCommitUncertain)

	// The caller reconciles with a snapshot. Here the rename did happen.
	if snap := mustSnapshot(t, newStoreAt(t, s.Dir())); len(snap.Jobs) != 1 || snap.Jobs[0].ID != "job-01" {
		t.Fatalf("reconcile snapshot: %+v", snap.Jobs)
	}
}

func TestStaleTemporaryFilesAreRemoved(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	stale := filepath.Join(s.Dir(), tempPrefix+"crashed")
	if err := os.WriteFile(stale, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustSnapshot(t, s)
	if _, err := os.Stat(stale); err != nil {
		t.Fatal("a read must not remove files")
	}
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temporary file survived a write: %v", err)
	}
}

func TestLockInodeIsStableAcrossWrites(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	lockBefore, err := os.Stat(s.LockPath())
	if err != nil {
		t.Fatal(err)
	}
	stateBefore, err := os.Stat(s.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	mustClaim(t, s, "lease-1", at(1))
	if _, err := s.Pause(ctx, true, at(2)); err != nil {
		t.Fatal(err)
	}
	lockAfter, err := os.Stat(s.LockPath())
	if err != nil {
		t.Fatal(err)
	}
	stateAfter, err := os.Stat(s.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(lockBefore, lockAfter) {
		t.Fatal("lock file inode changed")
	}
	if os.SameFile(stateBefore, stateAfter) {
		t.Fatal("state file was not atomically replaced")
	}
}

func TestFilesArePrivate(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "job-01", request("one"), at(0))
	for path, want := range map[string]os.FileMode{s.Dir(): 0o700, s.StatePath(): 0o600, s.LockPath(): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got&^want != 0 {
			t.Errorf("%s mode %v, want at most %v", path, got, want)
		}
	}
}

// Every operation rejects unusable state with an actionable error and leaves
// the file byte-for-byte unchanged.
func TestInvalidStateIsRejectedWithoutChange(t *testing.T) {
	valid := readFile(t, filepath.Join("testdata", "state-v1.json"))
	cases := map[string][]byte{
		"empty":          {},
		"garbage":        []byte("not json\n"),
		"truncated":      readFile(t, filepath.Join("testdata", "invalid-truncated.json")),
		"future version": readFile(t, filepath.Join("testdata", "invalid-future-version.json")),
		"unknown field":  readFile(t, filepath.Join("testdata", "invalid-unknown-field.json")),
		"orphan lease":   readFile(t, filepath.Join("testdata", "invalid-orphan-lease.json")),
		"version zero":   bytes.Replace(valid, []byte(`"version": 1`), []byte(`"version": 0`), 1),
		"no version":     bytes.Replace(valid, []byte(`"version": 1,`), nil, 1),
		"null version":   bytes.Replace(valid, []byte(`"version": 1`), []byte(`"version": 1, "version": null`), 1),
		"null marker":    bytes.Replace(valid, []byte(`"version": 1`), []byte(`"version": 1, "format": null`), 1),
		"string version": bytes.Replace(valid, []byte(`"version": 1`), []byte(`"version": "1"`), 1),
		"wrong format":   bytes.Replace(valid, []byte(StateFormat), []byte("other-tool"), 1),
		"trailing data":  append(append([]byte{}, valid...), []byte("{}\n")...),
		"json array":     []byte("[]"),
		"bad phase":      bytes.Replace(valid, []byte(`"phase": "queued"`), []byte(`"phase": "waiting"`), 1),
		"two states":     bytes.Replace(valid, []byte(`"phase": "queued"`), []byte(`"phase": "queued", "outcome": "failed"`), 1),
		"seq order":      bytes.Replace(valid, []byte(`"sequence": 3`), []byte(`"sequence": 2`), 1),
		"seq overflow":   bytes.Replace(valid, []byte(`"next_sequence": 4`), []byte(`"next_sequence": 3`), 1),
		"short commit":   bytes.Replace(valid, []byte(`"commit": "0123456789abcdef0123456789abcdef01234567"`), []byte(`"commit": "0123"`), 1),
		"verified active": bytes.Replace(valid, []byte(`"checkout_verified": false`),
			[]byte(`"checkout_verified": true`), 1),
		"unknown mode": bytes.Replace(valid, []byte(`"builder_mode": "dedicated"`), []byte(`"builder_mode": "shared"`), 1),
	}
	ctx := context.Background()
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			s := newStoreAt(t, dir)
			if err := os.WriteFile(s.StatePath(), data, 0o600); err != nil {
				t.Fatal(err)
			}
			ops := map[string]func() error{
				"snapshot": func() error { _, err := s.Snapshot(ctx); return err },
				"initialize": func() error {
					return s.Initialize(ctx, registration(dir, model.BuilderDedicated))
				},
				"enqueue": func() error { _, err := s.Enqueue(ctx, "job-09", request("x"), at(0)); return err },
				"claim":   func() error { _, err := s.Claim(ctx, "lease-9", at(0)); return err },
				"pause":   func() error { _, err := s.Pause(ctx, true, at(0)); return err },
				"resume":  func() error { return s.Resume(ctx) },
				"cancel":  func() error { _, err := s.Cancel(ctx, "job-02", at(0)); return err },
				"finalize": func() error {
					_, err := s.Finalize(ctx, "lease-7", Completion{Outcome: model.OutcomeFailed, FinishedAt: at(0), Safety: verified()})
					return err
				},
				"clear block": func() error { return s.ClearBlock(ctx, "lease-1") },
			}
			for op, fn := range ops {
				err := fn()
				var se *StateError
				if !errors.Is(err, ports.ErrInvalidState) || !errors.As(err, &se) {
					t.Fatalf("%s: got %v, want ErrInvalidState", op, err)
				}
				if se.Path != s.StatePath() || se.Hint == "" || !strings.Contains(err.Error(), s.StatePath()) {
					t.Fatalf("%s: error is not actionable: %v", op, err)
				}
			}
			if got := readFile(t, s.StatePath()); !bytes.Equal(got, data) {
				t.Fatal("invalid state was modified")
			}
		})
	}
}

func TestFutureVersionNamesUpgrade(t *testing.T) {
	_, err := decodeState(readFile(t, filepath.Join("testdata", "invalid-future-version.json")))
	if err == nil || !strings.Contains(err.Error(), "newer") || !strings.Contains(err.Error(), "upgrade xq") {
		t.Fatalf("future version error = %v", err)
	}
}

func TestSymlinkedStateIsRejected(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, model.BuilderDedicated)
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.Rename(s.StatePath(), target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, s.StatePath()); err != nil {
		t.Fatal(err)
	}
	_, err := s.Snapshot(ctx)
	wantErr(t, err, ports.ErrInvalidState)

	s2 := newStore(t, model.BuilderDedicated)
	if err := os.Remove(s2.LockPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "lock"), s2.LockPath()); err != nil {
		t.Fatal(err)
	}
	_, err = s2.Enqueue(ctx, "job-01", request("one"), at(0))
	wantErr(t, err, ports.ErrInvalidState)
}

// The checked-in version 1 fixtures must keep loading, and re-encoding them
// must reproduce the same bytes so the on-disk format cannot drift silently.
func TestVersion1FixturesRoundTrip(t *testing.T) {
	for _, name := range []string{"state-v1.json", "state-v1-blocked.json"} {
		t.Run(name, func(t *testing.T) {
			data := readFile(t, filepath.Join("testdata", name))
			st, err := decodeState(data)
			if err != nil {
				t.Fatal(err)
			}
			out, err := encodeState(st)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out, data) {
				t.Fatalf("re-encoded fixture differs:\n%s", out)
			}
		})
	}
}

func TestVersion1FixtureContent(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := newStoreAt(t, dir)
	if err := os.WriteFile(s.StatePath(), readFile(t, filepath.Join("testdata", "state-v1.json")), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := mustSnapshot(t, s)
	active := jobByID(t, snap, "job-02")
	if !snap.Paused || snap.CheckoutVerified || snap.Active == nil || snap.Active.Token != "lease-7" ||
		snap.Active.Journal.Process == nil || snap.Active.Journal.Process.PID != 4242 ||
		snap.Active.Journal.SavedCheckout.BranchRef != "refs/heads/main" ||
		active.Phase != model.PhaseStopping || active.Request.RequestID != "agent-42" ||
		active.Request.WaitTimeout != 10*time.Minute || active.Request.RunTimeout != 30*time.Minute ||
		active.Request.Source.WorkingDir != "App/Sources" || active.CancelRequestedAt == nil {
		t.Fatalf("unexpected fixture snapshot: %+v", snap)
	}
	done := jobByID(t, snap, "job-01")
	if done.ExitCode == nil || *done.ExitCode != 0 || done.Request.Argv[3] != "Team App" ||
		!done.LastOutputAt.Equal(time.Date(2026, 1, 15, 10, 0, 59, 500_000_000, time.UTC)) {
		t.Fatalf("terminal job: %+v", done)
	}

	// The fixture is live state: the active lease can finish and the next job runs.
	if _, err := s.Finalize(ctx, "lease-7", Completion{Outcome: model.OutcomeFailed, FinishedAt: at(200),
		Process: stoppedResult(1), Safety: verified()}); err != nil {
		t.Fatal(err)
	}
	if err := s.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if job := mustClaim(t, s, "lease-8", at(201)); job.ID != "job-03" {
		t.Fatalf("claimed %s", job.ID)
	}
	adm, err := s.Enqueue(ctx, "job-04", request("next"), at(202))
	if err != nil || adm.Job.Sequence != 4 {
		t.Fatalf("enqueue after fixture = %+v, %v", adm, err)
	}
}
