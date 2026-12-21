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
	report, err := c.observeBazelBlock(ctx, q, cmd)
	if err != nil {
		return err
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
		if p.ExitLogMatch {
			parent += ", matches exit log"
		}
		if p.WorkerFlag {
			parent += ", persistent worker flag"
		}
		fmt.Fprintf(&text, "  %s (%s, %s%s): %s\n", p.Kind, p.Source, p.Started, parent, p.Check)
	}
	if report.Observation == "marked_non_java" {
		fmt.Fprintln(&text, "An extra job process is still running. A matching JVM record does not confirm idle activity. Let the process exit before rechecking.")
	}
	if report.Omitted > 0 {
		fmt.Fprintf(&text, "  Other candidates omitted: %d\n", report.Omitted)
	}
	if report.OutputBase != "" {
		fmt.Fprintf(&text, "Output base: %s\n", report.OutputBase)
	}
	if report.WorkerRecord != "" {
		fmt.Fprintf(&text, "Original worker record: %s\n", report.WorkerRecord)
	}
	if report.ClientRecordIssue != "" {
		fmt.Fprintf(&text, "Client record: %s", report.ClientRecordIssue)
		if ms := report.ClientRecordOffsetMS; ms != nil {
			fmt.Fprintf(&text, " (%+d ms from the job boundary)", *ms)
		}
		fmt.Fprintln(&text)
	}
	if report.ClientRecordIssue == "after_exit" {
		switch {
		case report.OutputBase == "retired_records_match":
			fmt.Fprintln(&text, "The client file changed after exit. The original worker record and the server's retirement records still match.")
		case report.WorkerRecord == "not_recorded" || report.WorkerRecord == "incomplete":
			fmt.Fprintln(&text, "The client file changed after exit. A cache path cannot replace a missing original worker record. Leave the builder blocked.")
		}
	}
	if cmd.probeIdle {
		fmt.Fprintf(&text, "Live server check: %s\n", report.IdleProbe)
		fmt.Fprintln(&text, "The builder remains blocked. Only a separate recheck can verify the checkout and restore it.")
	} else {
		fmt.Fprintln(&text, "Read-only observation. No command was sent to Bazel. This does not clear a block or confirm idle activity.")
		if report.Observation == "no_live_candidates" && report.OutputBase == "retired_records_match" &&
			report.LaunchMatches && report.ClientRecorded {
			fmt.Fprintf(&text, "Review xq status %s --json and confirm the same job and block token.\n", report.Job)
			var option string
			switch {
			case cmd.bazelLocation.OutputBase != "":
				option = " --bazel-output-base PATH"
			case cmd.bazelLocation.SearchRoot != "":
				option = " --bazel-search-root PATH"
			}
			fmt.Fprintln(&text, "Use the same options once, for the first check or when new retirement evidence resolves a previous refusal.")
			fmt.Fprintf(&text, "  xq recheck %s --if-block TOKEN%s\n", report.Job, option)
		} else if report.OutputBase == "output_base_not_found" || report.OutputBase == "search_incomplete" {
			fmt.Fprintln(&text, "If the wrapper uses a custom cache, inspect that directory without starting Bazel.")
			fmt.Fprintf(&text, "  xq doctor --bazel %s --bazel-search-root PATH\n", report.Job)
		} else if report.OutputBase == "hint_unavailable" || report.OutputBase == "search_root_unavailable" {
			fmt.Fprintf(&text, "Check the path or try automatic discovery with xq doctor --bazel %s.\n", report.Job)
		}
	}
	_, err = io.WriteString(out, text.String())
	return err
}

func (c *CLI) observeBazelBlock(ctx context.Context, q queue, cmd *command) (ports.BazelReport, error) {
	state, ok := q.store.(ports.DiagnosticStore)
	if !ok {
		return ports.BazelReport{}, errors.New("the queue does not support passive diagnostics")
	}
	snap, err := state.DiagnosticSnapshot(ctx)
	if err != nil || snap.Registration != q.reg {
		return ports.BazelReport{}, errors.New("cannot read a consistent queue for this report")
	}
	job := resolveJob(snap, cmd.jobRef)
	if job == nil {
		return ports.BazelReport{}, errors.New("job not found in this queue")
	}
	_, token := snap.JobRecheck(*job)
	if token == "" || (cmd.ifBlock != "" && cmd.ifBlock != token) {
		return ports.BazelReport{}, ineligibleProcessBlock(snap, *job)
	}
	worker, ok := c.worker.(ports.BazelDiagnostics)
	if !ok {
		return ports.BazelReport{}, errors.New("this worker does not support Bazel diagnostics")
	}
	report, err := worker.DiagnoseBazel(ctx, snap, *job, ports.BazelDiagnosticOptions{
		BazelLocation: cmd.bazelLocation, ProbeIdle: cmd.name == "doctor" && cmd.probeIdle,
	})
	if err != nil {
		return ports.BazelReport{}, err
	}
	// A timer or another operator can move the queue while we inspect it.
	// Never present an observation as belonging to a later block.
	after, err := state.DiagnosticSnapshot(ctx)
	if err != nil || after.Registration != q.reg {
		return ports.BazelReport{}, errors.New("could not confirm the same queue after observation")
	}
	current := findStoredJob(after, job.ID)
	if current == nil {
		return ports.BazelReport{}, errors.New("job changed during observation")
	}
	if _, now := after.JobRecheck(*current); now != token {
		return ports.BazelReport{}, errors.New("the block changed during observation. Check the current status locally")
	}
	return report, ctx.Err()
}

// Another client may already have cleared the block. The job result is
// historical, and the absence of a token alone says nothing about dispatch.
func ineligibleProcessBlock(snapshot model.QueueSnapshot, job model.Job) error {
	ref := model.JobReference(job.Sequence)
	for _, slot := range snapshot.BuilderSlots() {
		b := slot.Block
		if b != nil && b.Active != nil && b.Active.JobID == job.ID {
			return fmt.Errorf("%s still blocks a builder. This request is ineligible. Check xq status %s --json and xq status --history-limit 0 --json locally", ref, ref)
		}
	}
	return fmt.Errorf("%s has no current process block to recheck. Check xq status --history-limit 0 --json for current dispatch", ref)
}

// Collect once, after recovery has released worker ownership, only for a
// refused Bazel probe. Observe the same registration, admission and block
// on both sides of the read. Never retry recovery or send another command.
func (c *CLI) recheckFailure(ctx context.Context, q queue, cmd *command, cause error) error {
	var refusal *ports.BazelRefusal
	if !errors.As(cause, &refusal) || refusal.Code == "" || ctx.Err() != nil {
		return cause
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	report, err := c.observeBazelBlock(ctx, q, cmd)
	if err != nil {
		return cause
	}
	report.AtRecheck = refusal.Code
	line, err := json.Marshal(report)
	if err != nil {
		return cause
	}
	return fmt.Errorf("%w\nFor support, share only this JSON line. No further command was sent to Bazel.\n%s", cause, line)
}
