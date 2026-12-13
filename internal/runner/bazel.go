package runner

import (
	"context"
	"errors"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// DiagnoseBazel constructs the same process spec as recovery, without
// acquiring worker ownership, enrolling a builder or calling Inspect (which
// can both write evidence and execute an info request).
func (r *Runner) DiagnoseBazel(ctx context.Context, snap model.QueueSnapshot, job model.Job, hint string) (ports.BazelReport, error) {
	index, token := snap.JobRecheck(job)
	if token == "" {
		return ports.BazelReport{}, errors.New("no current process block for this successful job")
	}
	observer, ok := r.deps.Process.(ports.BazelObserver)
	if !ok {
		return ports.BazelReport{}, errors.New("Bazel diagnostics require macOS")
	}
	w := &worker{r: r, reg: snap.Registration}
	if len(snap.Slots) != 0 {
		w.identities = slotIdentities(snap)
		w = w.forSlot(index)
	} else {
		reader, ok := r.deps.Repository.(interface {
			BoundBuilder(context.Context, model.QueueSnapshot) (model.Builder, error)
		})
		if !ok {
			return ports.BazelReport{}, errors.New("cannot inspect the registered builder")
		}
		var err error
		w.single, err = reader.BoundBuilder(ctx, snap)
		if err != nil || w.single.Identity.Root.Inode == 0 {
			return ports.BazelReport{}, errors.New("could not read the recorded builder identity")
		}
	}
	journal := snap.BuilderSlots()[index].Block.Active.Journal
	spec := w.processSpec(job)
	spec.ClientExit = &ports.ClientExit{At: *job.ExitedAt, Code: *job.ExitCode, RequireIdleServer: job.Diagnostic.Code == model.DiagToolUnverified}
	report := observer.ObserveBazel(ctx, spec, *journal.Process, job.Diagnostic.Message, hint)
	report.SchemaVersion = 1
	report.Job = model.JobReference(job.Sequence)
	report.Slot = model.SlotID(index)
	// JobRecheck permits only the three process-related diagnostic codes.
	report.Block = job.Diagnostic.Code
	return report, nil
}
