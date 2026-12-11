package repository

import (
	"context"
	"fmt"
	"os"
	"strings"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func jobRef(ctx context.Context, commonDir, jobID string) (string, error) {
	ref := "refs/xcodequeue/jobs/" + jobID
	if jobID == "" || strings.Contains(jobID, "/") {
		return "", fmt.Errorf("invalid job ID %q for a queue ref", jobID)
	}
	if _, err := git(ctx, commonDir, commonDir, "check-ref-format", ref); err != nil {
		return "", fmt.Errorf("invalid job ID %q: %w", jobID, err)
	}
	return ref, nil
}

func readPin(ctx context.Context, commonDir, ref string) (string, error) {
	_, err := git(ctx, commonDir, commonDir, "symbolic-ref", "--quiet", "--no-recurse", ref)
	if err == nil {
		return "", fmt.Errorf("%w: %s is symbolic", ports.ErrPinConflict, ref)
	}
	if !exitCode(err, 1) {
		return "", err
	}
	out, err := git(ctx, commonDir, commonDir, "rev-parse", "--verify", "--quiet", "--end-of-options", ref)
	if exitCode(err, 1) {
		return "", nil
	}
	return gitLine(out), err
}

func (r *Repository) Pin(ctx context.Context, repo model.Repository, jobID, commit string) error {
	ref, err := jobRef(ctx, repo.GitCommonDir, jobID)
	if err != nil {
		return err
	}
	if err := verifyCommit(ctx, repo.GitCommonDir, commit); err != nil {
		return err
	}
	return updatePin(ctx, repo.GitCommonDir, ref, "", commit)
}

func (r *Repository) Unpin(ctx context.Context, repo model.Repository, jobID, commit string) error {
	ref, err := jobRef(ctx, repo.GitCommonDir, jobID)
	if err != nil {
		return err
	}
	if !isObjectID(commit) {
		return fmt.Errorf("%q is not a full Git object ID", commit)
	}
	return updatePin(ctx, repo.GitCommonDir, ref, commit, "")
}

func updatePin(ctx context.Context, commonDir, ref, before, after string) error {
	current, err := readPin(ctx, commonDir, ref)
	if err != nil || current == after {
		return err
	}
	if current != before {
		return fmt.Errorf("%w: %s points to %s", ports.ErrPinConflict, ref, current)
	}

	args := []string{"update-ref", "--no-deref", "-d", ref, before}
	if after != "" {
		args = []string{"update-ref", "--no-deref", ref, after, strings.Repeat("0", len(after))}
	}
	_, err = git(ctx, commonDir, commonDir, append([]string{"-c", "core.hooksPath=" + os.DevNull}, args...)...)
	if err == nil {
		return nil
	}

	// Git atomically compares the ref under its own lock. After a failed
	// comparison, a concurrent caller may already have reached our result.
	current, readErr := readPin(ctx, commonDir, ref)
	if readErr != nil {
		return fmt.Errorf("update %s: %w", ref, readErr)
	}
	if current == after {
		return nil
	}
	if current != before {
		return fmt.Errorf("%w: %s points to %s", ports.ErrPinConflict, ref, current)
	}
	return fmt.Errorf("update %s: %w", ref, err)
}
