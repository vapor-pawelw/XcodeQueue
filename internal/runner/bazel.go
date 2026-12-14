package runner

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Use the same evidence requirements for inspection and recovery. A
// failed Xcode job with a server diagnostic must not turn into a generic
// helper-only recheck if its daemon file goes missing.
func clientExit(job model.Job, recheck *ports.ToolRecheck) *ports.ClientExit {
	return &ports.ClientExit{
		At: *job.ExitedAt, Code: *job.ExitCode, Recheck: recheck,
		RequireIdleServer: job.Diagnostic.Code == model.DiagToolUnverified ||
			job.Diagnostic.Code == model.DiagServerUnverified && job.Outcome == model.OutcomeFailed && job.CanCheckBazel(),
	}
}

// DiagnoseBazel constructs the same process spec as recovery. Never call
// Inspect (it can write evidence), enroll a builder or invoke recovery.
func (r *Runner) DiagnoseBazel(ctx context.Context, snap model.QueueSnapshot, job model.Job, opts ports.BazelDiagnosticOptions) (ports.BazelReport, error) {
	index, token := snap.JobRecheck(job)
	if token == "" || !job.CanCheckBazel() {
		return ports.BazelReport{}, errors.New("no eligible process block for this job")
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
	spec.ClientExit = clientExit(job, nil)
	var skipped string
	if opts.ProbeIdle {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		release, reason := r.reserveBazelProbe(ctx, snap.Registration, job.ID, token)
		if release == nil {
			opts.ProbeIdle = false
			skipped = reason
		} else {
			defer release()
		}
	}
	report := observer.ObserveBazel(ctx, spec, *journal.Process, job.Diagnostic.Message, opts)
	if skipped != "" {
		report.IdleProbe = skipped
	}
	report.SchemaVersion = 1
	report.Job = model.JobReference(job.Sequence)
	report.Slot = model.SlotID(index)
	// JobRecheck permits only the three process-related diagnostic codes.
	report.Block = job.Diagnostic.Code
	return report, nil
}

// Hold startup until after worker ownership is released. Otherwise an
// activating submitter could mistake this brief probe for a running worker.
// Do not ask a live owner to yield, create missing files or start a timer.
func (r *Runner) reserveBazelProbe(ctx context.Context, reg model.Registration, jobID, token string) (func(), string) {
	dir := reg.Repository.StateDir
	var held []*workerLock
	release := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].release()
		}
	}
	for _, name := range []string{startupLockName, workerLockName} {
		lock, ok, err := tryOpenLock(dir, name, os.O_RDONLY|syscall.O_NONBLOCK)
		if !ok {
			release()
			if err != nil {
				return nil, "coordination_unavailable"
			}
			return nil, "worker_busy"
		}
		held = append(held, lock)
	}
	// A recheck can finish between the CLI's read and the reservation.
	st, err := r.deps.OpenStore(dir)
	reader, ok := st.(ports.DiagnosticStore)
	if err != nil || !ok {
		release()
		return nil, "state_unavailable"
	}
	current, err := reader.DiagnosticSnapshot(ctx)
	if err != nil || current.Registration != reg {
		release()
		return nil, "state_unavailable"
	}
	if _, err := (recheckTarget{jobID: jobID, token: token}).slot(current); err != nil {
		release()
		return nil, "block_changed"
	}
	return release, ""
}
