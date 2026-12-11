package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"xcodequeue/internal/model"
)

// Spawner starts a worker process that outlives the activating caller.
type Spawner interface {
	// Spawn starts a detached worker for reg. The channel receives the
	// worker's exit result if it exits while the caller is still running; it
	// may never receive a value.
	Spawn(ctx context.Context, reg model.Registration) (<-chan error, error)
}

const (
	workerLogName  = "worker.log"
	workerLogLimit = 1 << 20
)

// WorkerLogPath returns the file that receives the detached worker's stdout
// and stderr when it is started by ExecSpawner.
func WorkerLogPath(stateDir string) string { return filepath.Join(stateDir, workerLogName) }

// ExecSpawner starts the worker as a new session leader, so it survives the
// submitter's exit and its terminal or process group signals. Standard input
// is /dev/null, output is appended to WorkerLogPath, and the working
// directory is the state directory so no task worktree stays in use.
type ExecSpawner struct {
	// Command returns the executable and its arguments that call
	// Runner.Serve for reg.Repository.StateDir, for example the xq binary
	// from os.Executable with a hidden worker subcommand.
	Command func(reg model.Registration) (path string, args []string, err error)
	// Env is the worker environment. Nil inherits the caller's environment,
	// which the process supervisor filters through its build allowlist.
	Env []string
}

func (s ExecSpawner) Spawn(ctx context.Context, reg model.Registration) (<-chan error, error) {
	return s.spawn(ctx, reg, nil)
}

func (s ExecSpawner) spawnWithLock(ctx context.Context, reg model.Registration, lock *workerLock) error {
	read, ready, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	_, err = s.spawn(ctx, reg, []*os.File{lock.f, ready})
	ready.Close()
	if err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := read.SetReadDeadline(deadline); err != nil {
			return err
		}
	}
	var ack [1]byte
	if _, err := io.ReadFull(read, ack[:]); err != nil {
		return fmt.Errorf("compatible worker did not acknowledge startup: %w; see %s", err, WorkerLogPath(reg.Repository.StateDir))
	}
	if ack[0] != workerReady {
		return errors.New("invalid worker startup acknowledgement")
	}
	return nil
}

func (s ExecSpawner) spawn(ctx context.Context, reg model.Registration, inherited []*os.File) (<-chan error, error) {
	if s.Command == nil {
		return nil, errors.New("no worker command is configured")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stateDir := reg.Repository.StateDir
	path, args, err := s.Command(reg)
	if err != nil {
		return nil, fmt.Errorf("worker command: %w", err)
	}
	logPath := WorkerLogPath(stateDir)
	if info, err := os.Lstat(logPath); err == nil && info.Mode().IsRegular() && info.Size() > workerLogLimit {
		_ = os.Rename(logPath, logPath+".1")
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open worker log: %w", err)
	}
	defer log.Close()

	if len(inherited) != 0 {
		args = append(append([]string(nil), args...), InheritWorkerLockFlag)
	}
	cmd := exec.Command(path, args...)
	cmd.ExtraFiles = inherited
	cmd.Dir = stateDir
	cmd.Env = s.Env
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start worker %s: %w", path, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return exited, nil
}
