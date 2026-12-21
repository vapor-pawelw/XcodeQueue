//go:build darwin

package process

import (
	"errors"
	"math"
	"os"
	"syscall"
	"time"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Compare the filesystem objects themselves across reads. Restoring an old
// mtime on a replaced or rewritten file does not restore its identity/ctime.
type bazelFileStamp struct {
	id                      model.FileIdentity
	born, modified, changed time.Time
	size                    int64
}

func bazelStamp(info os.FileInfo) (bazelFileStamp, bool) {
	id, err := fileid.Of(info)
	if err != nil {
		return bazelFileStamp{}, false
	}
	return bazelFileStamp{
		id: id, born: fileBirth(info), modified: info.ModTime(),
		changed: time.Unix(info.Sys().(*syscall.Stat_t).Ctimespec.Unix()), size: info.Size(),
	}, true
}

func (stamp bazelFileStamp) matches(info os.FileInfo) bool {
	other, ok := bazelStamp(info)
	return ok && other == stamp
}

var (
	checkWorkerRecord  = &bazelRecordError{"worker_record_unconfirmed", "the original worker record cannot establish which Bazel server ran the job"}
	checkRetiredServer = &bazelRecordError{"retired_server_changed", "could not confirm retirement of the original Bazel server"}
)

// The client file describes just the latest invocation. Once it changes,
// the only acceptable link to the job is the original worker's observation
// of a live JVM at this exact output base and startup inode. The caller has
// already matched that receipt to the launch, base and held descriptor.
func (r bazelReceipt) verifyRetirement(since startTime, exit *ports.ClientExit, now retiredEvidence, pid int) error {
	finished := exit.FinishedAt
	if finished == nil || r.Base == "" || r.Lock != now.lock.id ||
		r.file.born.Before(exit.At) || r.file.modified.Before(exit.At) || r.file.changed.After(*finished) ||
		r.file.modified.After(*finished) || r.file.born.After(*finished) {
		return checkWorkerRecord
	}
	// The server must predate the job's exit and have retired after the
	// latest client. Its startup command is immutable for a given JVM.
	if now.server.born.After(exit.At) || now.command.born.After(exit.At) || now.command.changed.After(exit.At) ||
		now.server.modified.Before(now.lock.modified) || now.server.modified.After(time.Now()) {
		return checkRetiredServer
	}
	if r.Version == 0 {
		// Earlier workers persisted the verified directory + lock identity
		// on refusal, without the JVM PID. Require the complete original
		// job (including this private record) to precede the later write.
		if !finished.Before(now.lock.modified) {
			return checkWorkerRecord
		}
		return nil
	}
	s := r.Server
	start, err := parseStartID(s.Start)
	if err != nil || s.PID <= 1 || s.PID > math.MaxInt32 || start.Sec <= 0 || startTimeOf(exit.At).before(start) ||
		s.ClientPID <= 1 || s.ClientPID > math.MaxInt32 || s.ClientPID == s.PID ||
		startTimeOf(s.ClientAt).before(since) || s.ClientAt.After(exit.At) ||
		s.Directory != now.server.id || s.Cmdline != now.command.id {
		return checkWorkerRecord
	}
	if now.lock.modified.After(exit.At) {
		if s.ClientPID == pid {
			return checkWorkerRecord
		}
	} else if s.ClientPID != pid || !s.ClientAt.Equal(now.lock.modified) {
		return checkWorkerRecord
	}
	// A PID can be reused. Only kernel-confirmed absence or a distinct,
	// later process proves that this particular JVM has exited.
	p, err := readProc(s.PID)
	if errors.Is(err, errNoProcess) || err == nil && start.before(p.Start) {
		return nil
	}
	return checkRetiredServer
}
