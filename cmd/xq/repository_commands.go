package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"xcodequeue/integrations"
	"xcodequeue/internal/cleanup"
	"xcodequeue/internal/install"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func runAgents(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 || (len(args) == 1 && args[0] != "--json") {
		fmt.Fprintln(stderr, "Usage: xq agents [--json]")
		return 2
	}
	assets, _, loadErr := integrations.Load()
	home, homeErr := os.UserHomeDir()
	executable, exeErr := os.Executable()
	if err := errors.Join(loadErr, homeErr, exeErr); err != nil {
		fmt.Fprintf(stderr, "xq agents: %v\n", err)
		return 1
	}
	status := (install.Installer{Assets: assets}).InspectGlobal(home, executable)
	var err error
	if len(args) == 1 {
		err = json.NewEncoder(stdout).Encode(status)
	} else {
		var output strings.Builder
		fmt.Fprintln(&output, "Account integrations (files only, trust is managed in each client)")
		for _, client := range status.Clients {
			fmt.Fprintf(&output, "  %-10s %s\n", client.Target, client.State)
			if client.Detail != "" {
				fmt.Fprintf(&output, "             %s\n", client.Detail)
			}
		}
		fmt.Fprintln(&output, "Use xq install --global CLIENT to install or update.")
		_, err = io.WriteString(stdout, output.String())
	}
	if err != nil {
		fmt.Fprintf(stderr, "xq agents: %v\n", err)
		return 1
	}
	return 0
}

func runInstall(ctx context.Context, repo ports.Repository, cwd string, args []string, stdout, stderr io.Writer) int {
	const usage = "Usage: xq install [--global] <claude|codex|opencode|all>"
	global := false
	if len(args) == 2 && args[0] == "--global" {
		global, args = true, args[1:]
	} else if len(args) == 2 && args[1] == "--global" {
		global, args = true, args[:1]
	}
	if len(args) != 1 || !validInstallTarget(args[0]) {
		fmt.Fprintln(stderr, usage)
		return 2
	}

	assets, manifests, err := integrations.Load()
	if err != nil {
		fmt.Fprintf(stderr, "xq install: %v\n", err)
		return 1
	}
	installer := install.Installer{Assets: assets, Manifests: manifests}
	var report install.Report
	prefix := ""
	if global {
		prefix = "~/"
		home, homeErr := os.UserHomeDir()
		executable, exeErr := os.Executable()
		if err = errors.Join(homeErr, exeErr); err == nil {
			report, err = installer.InstallGlobal(home, args[0], executable)
		}
	} else {
		var loc model.Location
		if loc, err = discover(ctx, repo, cwd); err == nil {
			report, err = installer.Install(loc.Worktree, args[0])
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "xq install: %v\n", err)
	}
	for _, conflict := range report.Conflicts {
		fmt.Fprintf(stderr, "xq install: conflict at %q: %s\n%s\n", prefix+conflict.Path, conflict.Reason, conflict.Resolution)
	}

	var output strings.Builder
	for _, name := range report.Changed {
		fmt.Fprintf(&output, "Installed %s%s\n", prefix, name)
	}
	for _, name := range report.Unchanged {
		fmt.Fprintf(&output, "Unchanged %s%s\n", prefix, name)
	}
	if len(report.TrustSteps) > 0 && (err != nil || len(report.Conflicts) > 0) {
		fmt.Fprintln(&output, "Resolve the reported issues and rerun installation before following the trust steps.")
	}
	for _, step := range report.TrustSteps {
		fmt.Fprintf(&output, "\n%s: %s\n", step.Target, step.Instruction)
	}
	if report.RepositoryInstructions != "" {
		fmt.Fprintf(&output, "\nOptional template to add to your repository instructions\n\n%s", report.RepositoryInstructions)
	}
	if output.Len() > 0 {
		if _, writeErr := io.WriteString(stdout, output.String()); writeErr != nil {
			fmt.Fprintf(stderr, "xq install: write report: %v\n", writeErr)
			return 1
		}
	}
	if err != nil || len(report.Conflicts) > 0 {
		return 1
	}
	return 0
}

func validInstallTarget(target string) bool {
	switch model.InstallTarget(target) {
	case model.InstallClaude, model.InstallCodex, model.InstallOpenCode, "all":
		return true
	default:
		return false
	}
}

func runClean(ctx context.Context, repo ports.Repository, supervisor ports.Process, verify cleanup.SlotVerifier, cwd string, args []string, stdout, stderr io.Writer) int {
	reg, queueStore, err := registeredStore(ctx, repo, cwd)
	if err != nil {
		fmt.Fprintf(stderr, "xq clean: %v\n", err)
		return 1
	}
	return cleanup.Run(ctx, args, reg, queueStore, supervisor.LookupIdentity, verify, stdout, stderr)
}

func registeredStore(ctx context.Context, repo ports.Repository, cwd string) (model.Registration, ports.Store, error) {
	loc, err := discover(ctx, repo, cwd)
	if err != nil {
		return model.Registration{}, nil, err
	}
	reg, err := repo.Registration(ctx, loc.Repository)
	if errors.Is(err, ports.ErrUnregistered) {
		err = fmt.Errorf("%w. Run xq init in this repository", err)
	}
	if err != nil {
		return model.Registration{}, nil, err
	}
	queueStore, err := openStore(reg.Repository.StateDir)
	return reg, queueStore, err
}

func discover(ctx context.Context, repo ports.Repository, cwd string) (model.Location, error) {
	loc, err := repo.Discover(ctx, cwd)
	if errors.Is(err, ports.ErrNotRepository) {
		err = fmt.Errorf("%w. Run this command from a Git working directory", err)
	}
	return loc, err
}
