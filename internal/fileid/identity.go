// Package fileid identifies a filesystem object independently of its path.
package fileid

import (
	"fmt"
	"os"
	"syscall"

	"xcodequeue/internal/model"
)

func Of(info os.FileInfo) (model.FileIdentity, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Ino == 0 {
		return model.FileIdentity{}, fmt.Errorf("filesystem identity is unavailable for %q", info.Name())
	}
	return model.FileIdentity{Device: uint64(stat.Dev), Inode: stat.Ino}, nil
}
