package checkoutlock

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
)

// ProbeIdle checks for an exclusive owner without waiting or creating a lock.
// The shared flock lets concurrent reports probe the same file and is held
// only long enough to recheck the directory entry.
func ProbeIdle(builder model.Builder) error {
	f, err := os.OpenFile(builder.MutationLock, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) && builder.Identity.Lock.Inode == 0 {
		return nil // An unbound legacy builder may have no lock yet.
	}
	if err != nil {
		return lockError(builder, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return lockError(builder, err)
	}
	id, err := fileid.Of(info)
	if err != nil {
		return lockError(builder, err)
	}
	if !info.Mode().IsRegular() || (builder.Identity.Lock.Inode != 0 && id != builder.Identity.Lock) {
		return lockError(builder, errReplaced)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = fmt.Errorf("another process holds the checkout lock: %w", err)
		}
		return lockError(builder, err)
	}
	// Verify the name still refers to the open file, even on a legacy queue.
	builder.Identity.Lock = id
	return CheckIdentity(builder)
}
