//go:build darwin

package process

import (
	"context"
	"errors"
	"syscall"
	"time"
)

// Detached helpers need not be our children, so waitid cannot wait for
// them. Subscribe to the kernel's exit event. Check identity again after
// subscribing in case a helper exited or the PID was reused in between.
// Callers must still scan for replacement processes before restoration.
func waitForHelperExits(ctx context.Context, helpers []procInfo) error {
	if len(helpers) == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	q, err := syscall.Kqueue()
	if err != nil {
		return err
	}
	syscall.CloseOnExec(q)
	defer syscall.Close(q)
	pending := make(map[int]bool, len(helpers))
	for _, p := range helpers {
		gone, err := helperHasExited(p)
		if err != nil {
			return err
		}
		if gone {
			continue
		}
		var watch syscall.Kevent_t
		syscall.SetKevent(&watch, p.PID, syscall.EVFILT_PROC, syscall.EV_ADD|syscall.EV_ONESHOT)
		watch.Fflags = syscall.NOTE_EXIT
		_, watchErr := syscall.Kevent(q, []syscall.Kevent_t{watch}, nil, nil)
		gone, err = helperHasExited(p)
		if err != nil {
			return err
		}
		if !gone {
			if watchErr != nil {
				return watchErr
			}
			pending[p.PID] = true
		}
	}
	if len(pending) == 0 {
		return ctx.Err()
	}

	// Wake a blocked kevent on cancellation. Join the callback before
	// closing q so it can never use a recycled file descriptor.
	var wake syscall.Kevent_t
	syscall.SetKevent(&wake, 1, syscall.EVFILT_USER, syscall.EV_ADD|syscall.EV_ONESHOT)
	if _, err := syscall.Kevent(q, []syscall.Kevent_t{wake}, nil, nil); err != nil {
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		wake.Flags = 0
		wake.Fflags = syscall.NOTE_TRIGGER
		for {
			if _, err := syscall.Kevent(q, []syscall.Kevent_t{wake}, nil, nil); !errors.Is(err, syscall.EINTR) {
				return
			}
		}
	})
	defer func() {
		if !stop() {
			<-done
		}
	}()

	end := time.Now().Add(detachedHelperLimit)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(end) {
		end = deadline
	}
	var events [16]syscall.Kevent_t
	for len(pending) != 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		left := time.Until(end)
		if left <= 0 {
			return context.DeadlineExceeded
		}
		timeout := syscall.NsecToTimespec(left.Nanoseconds())
		n, err := syscall.Kevent(q, nil, events[:], &timeout)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		for _, event := range events[:n] {
			if event.Flags&syscall.EV_ERROR != 0 {
				return syscall.Errno(event.Data)
			}
			if event.Filter == syscall.EVFILT_PROC && event.Fflags&syscall.NOTE_EXIT != 0 {
				delete(pending, int(event.Ident))
			}
		}
	}
	return ctx.Err()
}
