package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/worktreeid"
)

const registrationName = "registration.json"

type registrationRecord struct {
	Version      int                     `json:"version"`
	Registration model.Registration      `json:"registration"`
	Pending      bool                    `json:"pending,omitempty"`
	Identity     *model.WorktreeIdentity `json:"builder_identity,omitempty"`
}

func (r *Repository) expectedRegistration(repo model.Repository, mode model.BuilderMode) (model.Registration, error) {
	if !filepath.IsAbs(repo.GitCommonDir) || repo.ID != repositoryID(repo.GitCommonDir) ||
		repo.StateDir != filepath.Join(r.stateRoot, repo.ID) {
		return model.Registration{}, fmt.Errorf("invalid repository identity or state path %q", repo.StateDir)
	}
	var builderPath string
	switch mode {
	case model.BuilderDedicated:
		builderPath = filepath.Join(r.builderRoot, repo.ID)
	case model.BuilderMain:
		if !filepath.IsAbs(repo.MainWorktree) {
			return model.Registration{}, errors.New("repository has no main worktree to register")
		}
		builderPath = repo.MainWorktree
	default:
		return model.Registration{}, fmt.Errorf("invalid builder mode %q", mode)
	}
	return model.Registration{Repository: repo, Builder: model.Builder{Mode: mode, Path: builderPath}}, nil
}

func (r *Repository) readRegistration(repo model.Repository) (registrationRecord, error) {
	if _, err := r.expectedRegistration(repo, model.BuilderDedicated); err != nil {
		return registrationRecord{}, err
	}
	path := filepath.Join(repo.StateDir, registrationName)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return registrationRecord{}, fmt.Errorf("%w: %q", ports.ErrUnregistered, path)
	}
	if err != nil {
		return registrationRecord{}, err
	}
	var record registrationRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return registrationRecord{}, fmt.Errorf("read %q: %w", path, err)
	}
	want, err := r.expectedRegistration(repo, record.Registration.Builder.Mode)
	if record.Version != 1 || err != nil || record.Registration != want ||
		(record.Pending && want.Builder.Mode != model.BuilderDedicated) {
		return registrationRecord{}, fmt.Errorf("%w: invalid identity, mode, path or version in %q", ports.ErrRegistrationConflict, path)
	}
	return record, nil
}

func (r *Repository) Registration(ctx context.Context, repo model.Repository) (model.Registration, error) {
	record, err := r.readyRegistration(ctx, repo)
	if err != nil {
		return model.Registration{}, err
	}
	if err := record.verify(ctx); err != nil {
		return model.Registration{}, setupError(record.Registration, err)
	}
	return record.Registration, nil
}

func (r *Repository) ReadRegistration(ctx context.Context, repo model.Repository) (model.Registration, error) {
	record, err := r.readyRegistration(ctx, repo)
	if errors.Is(err, ports.ErrUnregistered) {
		// A missing registration next to durable jobs is a damaged queue,
		// not permission for an agent to start an independent build.
		for _, name := range []string{"state.json", registrationName} {
			_, statErr := os.Lstat(filepath.Join(repo.StateDir, name))
			if statErr == nil {
				return model.Registration{}, fmt.Errorf("%w: %s exists without a readable registration in %q", ports.ErrRegistrationConflict, name, repo.StateDir)
			}
			if !errors.Is(statErr, os.ErrNotExist) {
				return model.Registration{}, statErr
			}
		}
	}
	return record.Registration, err
}

func (r *Repository) readyRegistration(ctx context.Context, repo model.Repository) (registrationRecord, error) {
	if err := ctx.Err(); err != nil {
		return registrationRecord{}, err
	}
	record, err := r.readRegistration(repo)
	if err != nil {
		return registrationRecord{}, err
	}
	if record.Pending {
		return registrationRecord{}, setupError(record.Registration, errors.New("dedicated builder setup is incomplete; rerun init to check the worktree"))
	}
	return record, nil
}

func (r *Repository) Setup(ctx context.Context, repo model.Repository, mode model.BuilderMode) (model.Registration, error) {
	reg, err := r.expectedRegistration(repo, mode)
	if err != nil {
		return model.Registration{}, err
	}
	lock, err := lockSetup(ctx, repo, true)
	if err != nil {
		return model.Registration{}, setupError(reg, err)
	}
	defer lock.Close()

	if err := r.setupLocked(ctx, reg); err != nil {
		return model.Registration{}, setupError(reg, err)
	}
	return reg, nil
}

func lockSetup(ctx context.Context, repo model.Repository, create bool) (*os.File, error) {
	if err := ensureOutsideCheckout(ctx, repo.StateDir); err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(repo.StateDir, 0700); err != nil {
			return nil, err
		}
	}
	lock, err := acquireSetupLock(ctx, repo.StateDir)
	if !create && errors.Is(err, os.ErrNotExist) {
		return nil, ports.ErrUnregistered
	}
	return lock, err
}

// SetupPoolIf serializes conditional setup with all registrations, including
// ordinary init from another worktree. Keep setup.lock through creation so
// another init cannot initialize a fresh queue as a single.
func (r *Repository) SetupPoolIf(ctx context.Context, repo model.Repository, condition ports.PoolCondition, state ports.Store, enable func(model.Registration) error) (model.Registration, error) {
	reg, err := r.expectedRegistration(repo, model.BuilderDedicated)
	if err != nil {
		return model.Registration{}, err
	}
	lock, err := lockSetup(ctx, repo, condition == ports.PoolIfUnregistered)
	if err != nil {
		return model.Registration{}, setupError(reg, err)
	}
	switch condition {
	case ports.PoolIfUnregistered:
		defer lock.Close()
		// Even an incomplete registration belongs to a previous setup.
		if _, err := os.Lstat(filepath.Join(repo.StateDir, registrationName)); err == nil {
			return model.Registration{}, fmt.Errorf("%w: a builder is already registered or setup is incomplete", ports.ErrRegistrationConflict)
		} else if !errors.Is(err, os.ErrNotExist) {
			return model.Registration{}, err
		}
		// Protect an orphaned queue before touching Git. Pool reservation
		// checks absence again when creating the queue under the state lock.
		if _, err := state.Snapshot(ctx); err == nil {
			return model.Registration{}, fmt.Errorf("%w: queue state already exists at %q", ports.ErrRegistrationConflict, repo.StateDir)
		} else if !errors.Is(err, ports.ErrStateMissing) {
			return model.Registration{}, err
		}
		if err := r.setupLocked(ctx, reg); err != nil {
			return model.Registration{}, setupError(reg, err)
		}
	case ports.PoolIfPausedSingle:
		current, err := r.Registration(ctx, repo)
		// Existing registrations can require migration under worker then
		// setup ownership. Release before taking the worker lock. The
		// runner rechecks registration before reserving maintenance.
		lock.Close()
		if err != nil {
			return model.Registration{}, err
		}
		if current != reg {
			return model.Registration{}, fmt.Errorf("%w: a pool requires a single dedicated builder", ports.ErrRegistrationConflict)
		}
	default:
		lock.Close()
		return model.Registration{}, fmt.Errorf("unknown builder pool condition %q", condition)
	}
	if err := enable(reg); err != nil {
		return model.Registration{}, err
	}
	return reg, nil
}

func (r *Repository) setupLocked(ctx context.Context, reg model.Registration) error {
	repo := reg.Repository
	record, err := r.readRegistration(repo)
	switch {
	case err == nil:
		if record.Registration != reg {
			return fmt.Errorf("%w: use the existing %s builder at %q",
				ports.ErrRegistrationConflict, record.Registration.Builder.Mode, record.Registration.Builder.Path)
		}
		if !record.Pending {
			return record.verify(ctx)
		}
	case !errors.Is(err, ports.ErrUnregistered):
		return err
	}

	// A missing registration alongside existing queue state is evidence
	// loss. Reinitializing must not authorize a new checkout for old jobs.
	if _, err := os.Lstat(filepath.Join(repo.StateDir, "state.json")); err == nil {
		return fmt.Errorf("%w: existing queue state has no complete registration", ports.ErrRegistrationConflict)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err = (registrationRecord{Version: 1, Registration: reg}).bind(ctx, true)
	return err
}

func createBuilder(ctx context.Context, record registrationRecord) (model.WorktreeIdentity, error) {
	return createBuilderAt(ctx, record.Registration.Repository, record.Registration.PoolBuilder(0), func() error {
		record.Pending = true
		return writeRegistration(record)
	})
}

func createBuilderAt(ctx context.Context, repo model.Repository, b model.Builder, recordIntent func() error) (model.WorktreeIdentity, error) {
	path := b.Path
	if within(path, repo.StateDir) || within(repo.StateDir, path) {
		return model.WorktreeIdentity{}, errors.New("builder and state directories must be separate")
	}
	if _, err := os.Lstat(path); err == nil {
		return model.WorktreeIdentity{}, fmt.Errorf("dedicated builder path %q already exists; inspect it before retrying setup", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return model.WorktreeIdentity{}, err
	}
	if err := ensureOutsideCheckout(ctx, path); err != nil {
		return model.WorktreeIdentity{}, err
	}
	trees, err := listWorktrees(ctx, repo.GitCommonDir)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	for _, tree := range trees {
		treePath, err := resolvePath(tree.path)
		if err != nil {
			return model.WorktreeIdentity{}, err
		}
		if treePath == path {
			return model.WorktreeIdentity{}, fmt.Errorf("Git already lists a worktree at %q; inspect git worktree list before retrying setup", path)
		}
	}
	commit, err := git(ctx, repo.GitCommonDir, repo.GitCommonDir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return model.WorktreeIdentity{}, fmt.Errorf("resolve the repository's HEAD before creating a builder: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return model.WorktreeIdentity{}, err
	}
	if err := recordIntent(); err != nil {
		return model.WorktreeIdentity{}, err
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return model.WorktreeIdentity{}, err
	}
	created, err := os.Lstat(path)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	// Neither slot may populate a worktree before its root and admin
	// directory are bound. Git's implicit checkout would run too early.
	args := []string{"worktree", "add", "--detach", "--no-checkout", "--", path, gitLine(commit)}
	_, err = git(context.WithoutCancel(ctx), repo.GitCommonDir, repo.GitCommonDir, builderGitArgs(args...)...)
	if err != nil {
		return model.WorktreeIdentity{}, fmt.Errorf("create dedicated worktree: %w", err)
	}
	// Bind directly to Git's newly created metadata before any subsequent
	// subprocess can return a stale observation of the worktree.
	admin, err := worktreeid.LinkedGitDir(path, b.GitCommonDir)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	id, err := worktreeid.Capture(path, admin, b.GitCommonDir, checkoutlock.Identity(ctx, b))
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	return id, verifyBoundRoot(path, created, id)
}

// Disable only the LFS filter and checkout hooks. The asset phase
// materializes LFS payloads explicitly.
func builderGitArgs(args ...string) []string {
	return append([]string{"-c", "filter.lfs.process=", "-c", "filter.lfs.smudge=",
		"-c", "filter.lfs.required=false", "-c", "core.hooksPath=/dev/null"}, args...)
}

func builderGitDir(ctx context.Context, reg model.Registration) (string, error) {
	path := reg.Builder.Path
	root, common, err := gitLocation(ctx, path)
	if err != nil {
		return "", err
	}
	if root != path || common != reg.Repository.GitCommonDir {
		return "", fmt.Errorf("registered builder %q is no longer a worktree of %q", path, reg.Repository.GitCommonDir)
	}
	gitDir, err := worktreeGitDir(ctx, path)
	if err != nil {
		return "", err
	}
	if reg.Builder.Mode == model.BuilderMain {
		if gitDir != common {
			return "", fmt.Errorf("registered main builder %q now points to a linked worktree", path)
		}
		return gitDir, nil
	}
	if gitDir == common {
		return "", fmt.Errorf("dedicated builder %q points to the main Git directory", path)
	}
	live, err := worktreeid.LinkedGitDir(path, common)
	if err != nil {
		return "", err
	}
	if live != gitDir {
		return "", fmt.Errorf("worktree identity changed at %q during Git discovery", path)
	}
	return gitDir, nil
}

func ensureOutsideCheckout(ctx context.Context, path string) error {
	resolved, err := resolvePath(path)
	if err != nil {
		return err
	}
	if resolved != path {
		return fmt.Errorf("directory %q resolves to unexpected location %q", path, resolved)
	}
	dir := path
	for {
		info, err := os.Stat(dir)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%q is not a directory", dir)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		dir = filepath.Dir(dir)
	}
	_, err = git(ctx, dir, "", "rev-parse", "--absolute-git-dir")
	if err == nil {
		return fmt.Errorf("directory %q would be inside a Git checkout or metadata directory", path)
	}
	if notGitRepository(err) {
		return nil
	}
	return err
}

func setupError(reg model.Registration, err error) error {
	return fmt.Errorf("builder %q, queue state %q: %w", reg.Builder.Path, reg.Repository.StateDir, err)
}

func acquireSetupLock(ctx context.Context, dir string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(dir, "setup.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	retry := time.NewTicker(20 * time.Millisecond)
	defer retry.Stop()
	for {
		if err := ctx.Err(); err != nil {
			lock.Close()
			return nil, err
		}
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return lock, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			lock.Close()
			return nil, fmt.Errorf("lock registration: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
}

func writeRegistration(record registrationRecord) error {
	return writeSetupRecord(record.Registration.Repository.StateDir, registrationName, record)
}

func writeSetupRecord(dir, name string, value any) error {
	file, err := os.CreateTemp(dir, ".registration-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := json.NewEncoder(file).Encode(value); err != nil {
		file.Close()
		return err
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(syncErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
