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
	"time"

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
	// from os.Executable with a hidden worker subcommand. If startup
	// appends InheritWorkerLockFlag, the command calls Runner.ServeInherited.
	Command func(reg model.Registration) (path string, args []string, err error)
	// Env is the worker environment. Nil inherits the caller's environment,
	// which the process supervisor filters through its build allowlist.
	Env []string
}

func (s ExecSpawner) Spawn(ctx context.Context, reg model.Registration) (<-chan error, error) {
	_, exited, err := s.spawn(ctx, reg, nil)
	return exited, err
}

func (s ExecSpawner) spawnWithLock(ctx context.Context, reg model.Registration, lock, startup *workerLock, onReady func(context.Context) error) (err error) {
	read, ready, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	wait, permit, err := os.Pipe()
	if err != nil {
		ready.Close()
		return err
	}
	defer permit.Close()
	proc, exited, err := s.spawn(ctx, reg, []*os.File{lock.f, ready, wait, startup.f})
	ready.Close()
	wait.Close()
	if err != nil {
		return err
	}
	granted := false
	defer func() {
		if !granted {
			// No command or recovery can have run before permission. Stop
			// only this child and wait for its inherited locks to close.
			permit.Close()
			err = errors.Join(err, abortWorkerStartup(proc, exited))
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		if err := read.SetReadDeadline(deadline); err != nil {
			return err
		}
		if err := permit.SetWriteDeadline(deadline); err != nil {
			return err
		}
	}
	stop := context.AfterFunc(ctx, func() {
		_ = read.SetReadDeadline(time.Now())
		_ = permit.SetWriteDeadline(time.Now())
	})
	defer stop()
	var ack [1]byte
	if _, err := io.ReadFull(read, ack[:]); err != nil {
		return fmt.Errorf("compatible worker did not acknowledge startup: %w; see %s", err, WorkerLogPath(reg.Repository.StateDir))
	}
	if ack[0] != workerReady {
		return errors.New("invalid worker startup acknowledgement")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A fresh resume commits dispatch only after the replacement has
	// checked its registration, while both ownership locks are held.
	if onReady != nil {
		if err := onReady(ctx); err != nil {
			return err
		}
	}
	n, err := permit.Write([]byte{workerPermit})
	if n == 1 {
		// Once the byte was delivered the child owns dispatch. Even if
		// the write also reported an error, never kill it after that.
		granted = true
		return nil
	}
	return fmt.Errorf("grant worker startup permission: %w", errors.Join(err, io.ErrShortWrite))
}

func abortWorkerStartup(proc *os.Process, exited <-chan error) error {
	err := proc.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		err = nil
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-exited:
		return err
	case <-timer.C:
		return errors.Join(err, fmt.Errorf("worker %d did not exit after startup failed; check xq status and run xq recover after it exits", proc.Pid))
	}
}

func (s ExecSpawner) spawn(ctx context.Context, reg model.Registration, inherited []*os.File) (*os.Process, <-chan error, error) {
	if s.Command == nil {
		return nil, nil, errors.New("no worker command is configured")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	stateDir := reg.Repository.StateDir
	path, args, err := s.Command(reg)
	if err != nil {
		return nil, nil, fmt.Errorf("worker command: %w", err)
	}
	logPath := WorkerLogPath(stateDir)
	if info, err := os.Lstat(logPath); err == nil && info.Mode().IsRegular() && info.Size() > workerLogLimit {
		_ = os.Rename(logPath, logPath+".1")
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open worker log: %w", err)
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
		return nil, nil, fmt.Errorf("start worker %s: %w", path, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return cmd.Process, exited, nil
}
