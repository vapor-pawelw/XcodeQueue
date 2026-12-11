package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"xcodequeue/internal/ports"
)

const pinLedgerName = "runner-pins.json"

// pinLedger records the highest sequence through which every job is terminal
// and its source ref has been released. It bounds the startup sweep that
// retries ref releases interrupted by a crash.
type pinLedger struct {
	SchemaVersion   int    `json:"schema_version"`
	ReleasedThrough uint64 `json:"released_through"`
}

// sweepPins releases refs of terminal jobs after the ledger's watermark. A
// job referenced by a builder block keeps its ref, as does every queued or
// active job. The watermark advances only over a contiguous released prefix.
func (w *worker) sweepPins(ctx context.Context) {
	snap, err := w.store.Snapshot(ctx)
	if err != nil {
		return
	}
	ledger := w.readLedger()
	keep := make(map[string]bool)
	for _, slot := range snap.BuilderSlots() {
		if b := slot.Block; b != nil && b.Active != nil {
			keep[b.Active.JobID] = true
		}
	}
	mark, contiguous := ledger.ReleasedThrough, true
	for _, job := range snap.Jobs {
		if job.Sequence <= ledger.ReleasedThrough {
			continue
		}
		if job.Outcome == "" || keep[job.ID] {
			contiguous = false
			continue
		}
		err := w.deps().Repository.Unpin(ctx, w.reg.Repository, job.ID, job.Request.Source.Commit)
		if err != nil && !errors.Is(err, ports.ErrPinConflict) {
			w.logf("release ref for %s: %v", job.ID, err)
			contiguous = false
			continue
		}
		if contiguous {
			mark = job.Sequence
		}
	}
	if mark != ledger.ReleasedThrough {
		if err := w.writeLedger(pinLedger{SchemaVersion: 1, ReleasedThrough: mark}); err != nil {
			w.logf("record released refs: %v", err)
		}
	}
}

func (w *worker) ledgerPath() string { return filepath.Join(w.stateDir, pinLedgerName) }

func (w *worker) readLedger() pinLedger {
	data, err := os.ReadFile(w.ledgerPath())
	var ledger pinLedger
	if err == nil && json.Unmarshal(data, &ledger) == nil && ledger.SchemaVersion == 1 {
		return ledger
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.logf("read %s: %v; sweeping all job refs", w.ledgerPath(), err)
	}
	return pinLedger{SchemaVersion: 1}
}

func (w *worker) writeLedger(ledger pinLedger) error {
	data, err := json.Marshal(ledger)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(w.stateDir, pinLedgerName+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(data, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), w.ledgerPath())
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", w.ledgerPath(), err)
	}
	return nil
}
