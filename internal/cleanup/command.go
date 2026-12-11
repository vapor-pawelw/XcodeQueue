package cleanup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"xcodequeue/internal/model"
)

// Run handles arguments after "xq clean" and returns a CLI exit status.
func Run(ctx context.Context, args []string, reg model.Registration, store Store, lookup IdentityLookup, verify SlotVerifier, stdout, stderr io.Writer) int {
	var apply, asJSON bool
	for _, arg := range args {
		switch arg {
		case "--apply":
			apply = true
		case "--json":
			asJSON = true
		default:
			fmt.Fprintf(stderr, "xq clean: unexpected argument %q\nusage: xq clean [--apply] [--json]\n", arg)
			return 2
		}
	}
	report, err := clean(ctx, reg, store, lookup, verify, apply)
	exit := 0
	if report != nil {
		if writeErr := writeReport(stdout, report, asJSON); writeErr != nil {
			fmt.Fprintf(stderr, "xq clean: write report: %v\n", writeErr)
			exit = 1
		}
		for _, failure := range report.Failures {
			fmt.Fprintf(stderr, "xq clean: %q: %s\n", failure.Path, failure.Message)
			exit = 1
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "xq clean: %v\n", err)
		exit = 1
	}
	return exit
}

func writeReport(w io.Writer, report *Report, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(report)
	}
	status := "Cleanup preview"
	if report.Applied {
		status = "Cleanup applied"
	}
	if _, err := fmt.Fprintf(w, "%s (%d estimated bytes)\n", status, report.EstimatedBytes); err != nil {
		return err
	}
	for _, entry := range report.Entries {
		if _, err := fmt.Fprintf(w, "%d bytes\t%s\t%q\n", entry.Bytes, entry.Kind, entry.Path); err != nil {
			return err
		}
	}
	return nil
}
