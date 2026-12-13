//go:build darwin

package process

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// Darwin sysctl and wait constants from <sys/sysctl.h> and <sys/wait.h>.
// The struct kinfo_proc layout is shared by darwin/arm64 and darwin/amd64.
const (
	ctlKern       = 1
	kernArgmax    = 8
	kernProc      = 14
	kernProcPID   = 1
	kernProcPGRP  = 2
	kernProcAll   = 0
	kernProcUID   = 5
	kernProcArgs2 = 49

	kinfoSize   = 648
	offStartSec = 0
	offStartUs  = 8
	offStat     = 36
	offPID      = 40
	offComm     = 243
	commLen     = 17
	offPPID     = 560
	offPGID     = 564
	statZombie  = 5
	offFlag     = 32
	flagExiting = 0x2000 // P_WEXIT

	idPID      = 1
	waitExited = 0x4
	waitNoWait = 0x20
	siginfoLen = 104
)

const platformSupported = true

// sysctl uses the stable __sysctl system call so the package needs no cgo or
// third-party module.
func sysctl(mib []int32, out []byte) (int, error) {
	n := uintptr(len(out))
	var p unsafe.Pointer
	if len(out) > 0 {
		p = unsafe.Pointer(&out[0])
	}
	_, _, errno := syscall.Syscall6(syscall.SYS___SYSCTL,
		uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)),
		uintptr(p), uintptr(unsafe.Pointer(&n)), 0, 0)
	if errno != 0 {
		return int(n), errno
	}
	return int(n), nil
}

func parseKinfo(raw []byte) procInfo {
	comm := raw[offComm : offComm+commLen]
	if i := bytes.IndexByte(comm, 0); i >= 0 {
		comm = comm[:i]
	}
	return procInfo{
		PID:     int(int32(binary.LittleEndian.Uint32(raw[offPID:]))),
		PPID:    int(int32(binary.LittleEndian.Uint32(raw[offPPID:]))),
		PGID:    int(int32(binary.LittleEndian.Uint32(raw[offPGID:]))),
		Zombie:  raw[offStat] == statZombie,
		Exiting: binary.LittleEndian.Uint32(raw[offFlag:])&flagExiting != 0,
		Comm:    string(comm),
		Start: startTime{
			Sec:  int64(binary.LittleEndian.Uint64(raw[offStartSec:])),
			Usec: int32(binary.LittleEndian.Uint32(raw[offStartUs:])),
		},
	}
}

// readProc returns the kernel record for pid, including a zombie.
func readProc(pid int) (procInfo, error) {
	if pid <= 0 {
		return procInfo{}, fmt.Errorf("invalid pid %d", pid)
	}
	buf := make([]byte, kinfoSize)
	n, err := sysctl([]int32{ctlKern, kernProc, kernProcPID, int32(pid)}, buf)
	if err != nil {
		return procInfo{}, fmt.Errorf("read process %d: %w", pid, err)
	}
	if n == 0 {
		return procInfo{}, errNoProcess
	}
	if n != kinfoSize {
		return procInfo{}, fmt.Errorf("read process %d: unexpected record size %d", pid, n)
	}
	return parseKinfo(buf), nil
}

func listProcs(filter, arg int32) ([]procInfo, error) {
	mib := []int32{ctlKern, kernProc, filter, arg}
	for attempt := 0; attempt < 8; attempt++ {
		size, err := sysctl(mib, nil)
		if err != nil {
			return nil, fmt.Errorf("list processes: %w", err)
		}
		buf := make([]byte, size+size/4+16*kinfoSize)
		n, err := sysctl(mib, buf)
		if errors.Is(err, syscall.ENOMEM) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list processes: %w", err)
		}
		if n%kinfoSize != 0 {
			return nil, fmt.Errorf("list processes: unexpected size %d", n)
		}
		procs := make([]procInfo, 0, n/kinfoSize)
		for off := 0; off < n; off += kinfoSize {
			procs = append(procs, parseKinfo(buf[off:off+kinfoSize]))
		}
		return procs, nil
	}
	return nil, errors.New("list processes: process table kept growing")
}

func listGroup(pgid int) ([]procInfo, error) { return listProcs(kernProcPGRP, int32(pgid)) }

// listSession filters the process table with getsid because XNU rejects the
// KERN_PROC_SESSION sysctl filter with ENOENT.
func listSession(sid int) ([]procInfo, error) {
	all, err := listAll()
	if err != nil {
		return nil, err
	}
	var members []procInfo
	for _, p := range all {
		if s, err := syscall.Getsid(p.PID); err == nil && s == sid {
			members = append(members, p)
		}
	}
	return members, nil
}

func listUser(uid int) ([]procInfo, error) { return listProcs(kernProcUID, int32(uid)) }

func listAll() ([]procInfo, error) { return listProcs(kernProcAll, 0) }

func argMax() (int, error) {
	buf := make([]byte, 4)
	if _, err := sysctl([]int32{ctlKern, kernArgmax}, buf); err != nil {
		return 0, err
	}
	return int(int32(binary.LittleEndian.Uint32(buf))), nil
}

// processEnv returns the environment a process received at exec. The kernel
// reads it from the strings area, so later setenv calls do not hide it.
func processEnv(pid int, buf []byte) ([]string, error) {
	data, argc, err := execStrings(pid, buf)
	if err != nil {
		return nil, err
	}
	var env []string
	for idx := 0; len(data) > 0; idx++ {
		end := bytes.IndexByte(data, 0)
		if end < 0 {
			end = len(data)
		}
		s := data[:end]
		if idx >= argc {
			if len(s) == 0 {
				break
			}
			env = append(env, string(s))
		}
		if end == len(data) {
			break
		}
		data = data[end+1:]
	}
	return env, nil
}

// execStrings returns the kernel's argv followed by the exec environment.
// Neither the buffer nor its contents are included in diagnostics.
func execStrings(pid int, buf []byte) ([]byte, int, error) {
	n, err := sysctl([]int32{ctlKern, kernProcArgs2, int32(pid)}, buf)
	if err != nil {
		return nil, 0, err
	}
	data := buf[:n]
	if len(data) < 4 {
		return nil, 0, syscall.EINVAL
	}
	argc := int(int32(binary.LittleEndian.Uint32(data)))
	data = data[4:]
	// Skip exec path and its NUL padding.
	i := bytes.IndexByte(data, 0)
	if i < 0 || argc < 0 || argc > len(data) {
		return nil, 0, syscall.EINVAL
	}
	data = data[i:]
	for len(data) > 0 && data[0] == 0 {
		data = data[1:]
	}
	return data, argc, nil
}

// waitExit blocks until pid has exited without reaping it. Keeping the zombie
// reserves the PID, which is also the group and session ID, so signals sent to
// the group can never reach a process that reused the number.
func waitExit(pid int) error {
	var info [siginfoLen]byte
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, idPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), waitExited|waitNoWait, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

func fileBirth(info os.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(st.Birthtimespec.Unix())
	}
	return info.ModTime()
}

// proc_info constants from <sys/proc_info.h>. struct proc_vnodepathinfo holds
// two struct vnode_info_path values (a 152-byte struct vnode_info followed by
// a MAXPATHLEN path), the current and the root directory.
const (
	procInfoCallPIDInfo  = 2
	procPIDVnodePathInfo = 9
	vnodeInfoSize        = 152
	maxPathLen           = 1024
	vnodePathInfoSize    = 2 * (vnodeInfoSize + maxPathLen)
	errProcInfoNoProcess = syscall.ESRCH
)

// processCwd returns a process's current working directory as an absolute,
// symlink-free path. Unlike its exec environment, the kernel reports it for
// platform binaries of the same user.
func processCwd(pid int) (string, error) {
	buf := make([]byte, vnodePathInfoSize)
	n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, procInfoCallPIDInfo, uintptr(pid),
		procPIDVnodePathInfo, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if errno == errProcInfoNoProcess {
		return "", errNoProcess
	}
	if errno != 0 {
		return "", fmt.Errorf("read working directory of process %d: %w", pid, errno)
	}
	if int(n) != len(buf) {
		return "", fmt.Errorf("read working directory of process %d: unexpected size %d", pid, n)
	}
	path := buf[vnodeInfoSize : vnodeInfoSize+maxPathLen]
	if i := bytes.IndexByte(path, 0); i >= 0 {
		path = path[:i]
	}
	if len(path) == 0 || path[0] != '/' {
		return "", fmt.Errorf("working directory of process %d is unknown", pid)
	}
	return string(path), nil
}

func processSession(pid int) (int, error) {
	sid, err := syscall.Getsid(pid)
	if errors.Is(err, syscall.ESRCH) {
		return 0, errNoProcess
	}
	return sid, err
}
