package cli

import (
	"os"
	"syscall"

	"xcodequeue/internal/ports"
)

// The file store commits each immutable revision by atomic replacement.
// Pin the file before Snapshot so even multiple commits during Git verification
// cannot reuse its inode. This does not hold a queue lock or read state bytes.
type stateRevision struct {
	file *os.File
	info os.FileInfo
}

func observeRevision(state ports.Store) stateRevision {
	files, ok := state.(interface{ StatePath() string })
	if !ok {
		return stateRevision{}
	}
	file, err := os.OpenFile(files.StatePath(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return stateRevision{}
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return stateRevision{}
	}
	return stateRevision{file: file, info: info}
}

func (r stateRevision) current() bool {
	if r.file == nil {
		return false // No reliable observation. Read again after verification.
	}
	now, err := os.Lstat(r.file.Name())
	return err == nil && os.SameFile(r.info, now) && r.info.Size() == now.Size() && r.info.ModTime().Equal(now.ModTime())
}
