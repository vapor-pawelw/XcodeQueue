package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Keep this support report separate from the regular doctor report. Even
// on a failure never fall back to printing registration paths or job text.
func (c *CLI) bazelDoctor(ctx context.Context, loc model.Location, cmd *command, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	q, err := c.registeredQueue(ctx, loc)
	if err != nil {
		return errors.New("cannot read the registered queue for this report")
	}
	state, ok := q.store.(ports.DiagnosticStore)
	if !ok {
		return errors.New("the queue does not support passive diagnostics")
	}
	snap, err := state.DiagnosticSnapshot(ctx)
	if err != nil || snap.Registration != q.reg {
		return errors.New("cannot read a consistent queue for this report")
	}
	job := resolveJob(snap, cmd.jobRef)
	if job == nil {
		return errors.New("job not found in this queue")
	}
	_, token := snap.JobRecheck(*job)
	if token == "" || job.Outcome != model.OutcomeSucceeded {
		return errors.New("no eligible process block for this job. Check its current status locally")
	}
	worker, ok := c.worker.(ports.BazelDiagnostics)
	if !ok {
		return errors.New("this worker does not support Bazel diagnostics")
	}
	report, err := worker.DiagnoseBazel(ctx, snap, *job, ports.BazelDiagnosticOptions{
		OutputBase: cmd.bazelOutputBase, ProbeIdle: cmd.probeIdle,
	})
	if err != nil {
		return err
	}
	// A timer or another operator can move the queue while we inspect it.
	// Never present an observation as belonging to a later block.
	after, err := state.DiagnosticSnapshot(ctx)
	if err != nil || after.Registration != q.reg {
		return errors.New("could not confirm the same queue after observation")
	}
	current := findStoredJob(after, job.ID)
	if current == nil {
		return errors.New("job changed during observation")
	}
	if _, now := after.JobRecheck(*current); now != token || current.Outcome != model.OutcomeSucceeded {
		return errors.New("the block changed during observation. Check the current status locally")
	}
	if cmd.json {
		return json.NewEncoder(out).Encode(report)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Bazel report for %s (%s, %s)\n", report.Job, report.Slot, report.Platform)
	fmt.Fprintf(&text, "At job exit: %s (%s)\n", report.AtExit, report.Block)
	if len(report.LogSurvivors) != 0 {
		fmt.Fprintf(&text, "Survivor hints in the job log: %s\n", strings.Join(report.LogSurvivors, ", "))
	}
	fmt.Fprintf(&text, "Now: %s\n", report.Observation)
	fmt.Fprintf(&text, "Launch matches: %t\nBazel client recorded: %t\nGroup members: %d, marked: %d, unknown: %d\n",
		report.LaunchMatches, report.ClientRecorded, report.GroupMembers, report.Marked, report.Unknown)
	for _, p := range report.Candidates {
		parent := ""
		if p.ServerChild {
			parent = ", child of a Bazel server"
		}
		if p.WorkerFlag {
			parent += ", persistent worker flag"
		}
		fmt.Fprintf(&text, "  %s (%s, %s%s): %s\n", p.Kind, p.Source, p.Started, parent, p.Check)
	}
	if report.Omitted > 0 {
		fmt.Fprintf(&text, "  Other candidates omitted: %d\n", report.Omitted)
	}
	if report.OutputBase != "" {
		fmt.Fprintf(&text, "Output base: %s\n", report.OutputBase)
	}
	if cmd.probeIdle {
		fmt.Fprintf(&text, "Live server check: %s\n", report.IdleProbe)
		fmt.Fprintln(&text, "The builder remains blocked. Only a separate recheck can verify the checkout and restore it.")
	} else {
		fmt.Fprintln(&text, "Read-only observation. No command was sent to Bazel. This does not clear a block or confirm idle activity.")
		if cmd.bazelOutputBase != "" && report.Block == model.DiagToolUnverified &&
			report.Observation == "no_live_candidates" && report.OutputBase == "retired_records_match" &&
			report.LaunchMatches && report.ClientRecorded {
			fmt.Fprintf(&text, "If the first recheck was refused while Bazel was running, review xq status %s --json.\n", report.Job)
			fmt.Fprintln(&text, "For the same job and unchanged block token, verify once with the same original path.")
			fmt.Fprintf(&text, "  xq recheck %s --if-block TOKEN --bazel-output-base PATH\n", report.Job)
		}
	}
	_, err = io.WriteString(out, text.String())
	return err
}
