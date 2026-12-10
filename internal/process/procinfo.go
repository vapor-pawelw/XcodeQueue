package process

import (
	"fmt"
	"time"
)

type procInfo struct {
	PID     int
	PPID    int
	PGID    int
	Start   startTime
	Zombie  bool
	Exiting bool   // The kernel is tearing the process down.
	Comm    string // Executable name, truncated by the kernel to 16 bytes.
}

// startTime is the kernel's process start time. Together with the PID it is
// the start discriminator in model.ProcessIdentity.StartID.
type startTime struct {
	Sec  int64
	Usec int32
}

func (t startTime) String() string { return fmt.Sprintf("%d.%06d", t.Sec, t.Usec) }

func (t startTime) before(o startTime) bool {
	return t.Sec < o.Sec || (t.Sec == o.Sec && t.Usec < o.Usec)
}

func startTimeOf(t time.Time) startTime {
	return startTime{Sec: t.Unix(), Usec: int32(t.Nanosecond() / 1000)}
}

func parseStartID(id string) (startTime, error) {
	var t startTime
	if _, err := fmt.Sscanf(id, "%d.%06d", &t.Sec, &t.Usec); err != nil || t.String() != id {
		return startTime{}, fmt.Errorf("invalid process start ID %q", id)
	}
	return t, nil
}
