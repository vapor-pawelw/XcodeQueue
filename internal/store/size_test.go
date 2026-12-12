package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestSnapshotPinsRevisionWithoutBlockingCancellation(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "first", request("one"), at(0))
	mustClaim(t, s, "lease", at(1))

	// Stop the reader between opening and decoding, as if a large history
	// took longer to decode than the interval between wait polls.
	reader := newStoreAt(t, s.Dir())
	old, err := reader.openSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := s.Cancel(ctx, "first", at(2)); err != nil {
		t.Fatalf("reader blocked cancellation: %v", err)
	}
	previous, err := old.read()
	if err != nil {
		t.Fatal(err)
	}
	if previous.snap.Jobs[0].CancelRequestedAt != nil {
		t.Fatal("reading the original descriptor observed the replacement")
	}
	current := mustSnapshot(t, reader)
	if current.Active == nil || current.Jobs[0].CancelRequestedAt == nil || !current.Jobs[0].CancelRequestedAt.Equal(at(2)) {
		t.Fatal("a fresh snapshot did not observe the cancellation")
	}
	done, err := s.Finalize(ctx, "lease", Completion{Outcome: model.OutcomeFailed, FinishedAt: at(3), Safety: verified()})
	if err != nil || done.Outcome != model.OutcomeCancelled {
		t.Fatalf("cancellation lost at finalization: %q, %v", done.Outcome, err)
	}
}

func TestSnapshotWaitsForWriterAndHonorsContext(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	lock, err := s.acquireLock(t.Context(), lockExclusive)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	_, err = s.Snapshot(ctx)
	wantErr(t, err, context.DeadlineExceeded)
}

func TestSnapshotRejectsChangedOrUnsafeRevision(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	f, err := s.openSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// A size change in place is never how a queue transaction commits.
	if err := os.Truncate(s.StatePath(), int64(f.size+1)); err != nil {
		t.Fatal(err)
	}
	_, err = f.read()
	wantErr(t, err, ports.ErrInvalidState)
	if err := os.Truncate(s.StatePath(), maxStateLen+1); err != nil {
		t.Fatal(err)
	}
	_, err = s.Snapshot(t.Context())
	wantErr(t, err, ports.ErrInvalidState)
	if err := os.Remove(s.StatePath()); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(s.StatePath(), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = s.Snapshot(t.Context())
	wantErr(t, err, ports.ErrInvalidState)
}

func TestLargeLegacyStateStaysCompactAndPreservesHistory(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "old", request("one"), at(0))
	mustClaim(t, s, "lease", at(1))
	if _, err := s.Finalize(t.Context(), "lease", Completion{Outcome: model.OutcomeFailed, FinishedAt: at(2), Safety: verified()}); err != nil {
		t.Fatal(err)
	}

	// Model an old failure with thousands of inline diagnostics and literal
	// HTML-sensitive characters, just below the compact formatting threshold.
	var doc stateDoc
	if err := json.Unmarshal(readFile(t, s.StatePath()), &doc); err != nil {
		t.Fatal(err)
	}
	item := assetDiagnosticDoc{
		Path: "Vendor/image.bin", ObjectID: strings.Repeat("a", 64),
		Code: "missing_lfs_object", Message: "Object unavailable", Hint: "Run git lfs fetch <remote> <commit>.",
	}
	for i := 0; i < 4500; i++ {
		doc.Jobs[0].AssetDiagnostics = append(doc.Jobs[0].AssetDiagnostics, item)
	}
	var seed bytes.Buffer
	enc := json.NewEncoder(&seed)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.StatePath(), seed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pause(t.Context(), false, at(3)); err != nil {
		t.Fatal(err)
	}
	data := readFile(t, s.StatePath())
	if bytes.Count(data, []byte("\n")) > 1 || len(data) > seed.Len()+1 {
		t.Fatalf("rewrite inflated compact state from %d to %d bytes", seed.Len(), len(data))
	}
	snap := mustSnapshot(t, newStoreAt(t, s.Dir()))
	if !snap.Paused || len(snap.Jobs) != 1 || len(snap.Jobs[0].AssetDiagnostics) != len(doc.Jobs[0].AssetDiagnostics) {
		t.Fatal("large state lost history or the pause")
	}
	for _, d := range snap.Jobs[0].AssetDiagnostics {
		if d.Path != item.Path || d.ObjectID != item.ObjectID || d.Hint != item.Hint {
			t.Fatal("legacy asset diagnostic changed")
		}
	}
}

func TestAdmissionReservesRoomForUnfinishedJobs(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	req := request("one")
	req.RequestID = "retry"
	mustEnqueue(t, s, "first", req, at(0))
	var doc stateDoc
	if err := json.Unmarshal(readFile(t, s.StatePath()), &doc); err != nil {
		t.Fatal(err)
	}
	// Seed a previously admitted backlog. Its compact bytes are small, but
	// the reserve for terminal records exhausts the admission budget.
	count := (maxStateLen - transitionReserve) / unfinishedJobReserve
	for i := 1; i < count; i++ {
		j := doc.Jobs[0]
		j.Request.RequestID = ""
		j.Sequence = doc.NextSequence
		j.ID = fmt.Sprintf("prior-%d", j.Sequence)
		doc.NextSequence++
		doc.Jobs = append(doc.Jobs, j)
	}
	seed, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.StatePath(), seed, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = s.Enqueue(t.Context(), "unsafe", request("two"), at(1))
	if !errors.Is(err, ports.ErrInvalidTransition) || !strings.Contains(err.Error(), "64 MiB") || !strings.Contains(err.Error(), "unfinished") {
		t.Fatalf("admission refusal = %v", err)
	}
	replay, err := s.Enqueue(t.Context(), "retry-id", req, at(2))
	if err != nil || replay.Created || replay.Job.ID != "first" {
		t.Fatalf("idempotent retry = %v, %v", replay, err)
	}
	if !bytes.Equal(seed, readFile(t, s.StatePath())) {
		t.Fatal("refusal or retry changed existing state")
	}
	job := mustClaim(t, s, "lease", at(3))
	if job.ID != "first" {
		t.Fatalf("wrong job claimed: %q", job.ID)
	}
	if err := s.UpdateActive(t.Context(), "lease", ActiveUpdate{
		Journal: &model.RecoveryJournal{SavedCheckout: &model.SavedCheckout{Commit: commitB}, StageStarted: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Finalize(t.Context(), "lease", Completion{
		Outcome: model.OutcomeFailed, FinishedAt: at(4), Safety: blocked("restore_failed"),
		Diagnostic: &model.Diagnostic{Code: "assets_missing", Message: strings.Repeat("x", 8<<10)},
	}); err != nil {
		t.Fatal(err)
	}
	snap := mustSnapshot(t, s)
	if len(snap.Jobs) != count || snap.Block == nil || snap.Block.Active == nil ||
		snap.Block.Active.Journal.SavedCheckout == nil || snap.Block.Active.Journal.SavedCheckout.Commit != commitB {
		t.Fatal("refusal prevented finalization or lost recovery evidence")
	}
}

func TestOversizedTransitionDoesNotReplaceReadableState(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	mustEnqueue(t, s, "first", request("one"), at(0))
	mustClaim(t, s, "lease", at(1))
	before := readFile(t, s.StatePath())
	s.hooks.beforeReplace = func() error {
		t.Fatal("oversized data reached atomic replacement")
		return nil
	}
	// Each NUL expands to six bytes in JSON. The guard must measure the
	// actual encoded document on non-admission writes too.
	_, err := s.Finalize(t.Context(), "lease", Completion{
		Outcome: model.OutcomeFailed, FinishedAt: at(2), Safety: verified(),
		Diagnostic: &model.Diagnostic{Code: "unexpected", Message: strings.Repeat("\x00", maxStateLen/6+1)},
	})
	if !errors.Is(err, ports.ErrInvalidTransition) || !strings.Contains(err.Error(), "64 MiB") || errors.Is(err, ports.ErrCommitUncertain) {
		t.Fatalf("oversized completion = %v", err)
	}
	if !bytes.Equal(before, readFile(t, s.StatePath())) {
		t.Fatal("an oversized write changed the previous state")
	}
	snap := mustSnapshot(t, newStoreAt(t, s.Dir()))
	if snap.Active == nil || snap.Active.Token != "lease" || snap.Jobs[0].Outcome != "" {
		t.Fatal("active lease was lost")
	}
}
