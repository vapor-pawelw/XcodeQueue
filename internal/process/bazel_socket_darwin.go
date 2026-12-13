package process

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"syscall"
	"time"
	"unsafe"

	"xcodequeue/internal/process/bazelrpc"
)

// The command server listens on loopback. Verify both the listener and
// the accepted end of our connection in the very same JVM before sending
// anything. An existing client is a reason to stop here: even a nonblocking
// info request could interrupt a command started with --preemptible.
func connectBazel(ctx context.Context, proc procInfo, addr netip.AddrPort) (net.Conn, error) {
	if _, err := bazelSockets(proc, addr, netip.AddrPort{}); err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, checkDial
	}
	local := conn.LocalAddr().(*net.TCPAddr).AddrPort()
	// Dial can return before the server has called accept. Bound the wait
	// with the caller's deadline. A different peer is never retried.
	for {
		accepted, err := bazelSockets(proc, addr, local)
		if err != nil {
			conn.Close()
			return nil, err
		}
		if accepted {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			conn.Close()
			return nil, ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// Darwin <sys/proc_info.h>, 64-bit proc_fdinfo and socket_fdinfo.
// As with processCwd, require the exact record size for the known ABI.
const (
	procPIDListFDs        = 1
	fdInfoSize            = 8
	proxFDTypeSocket      = 2
	procInfoCallPIDFDInfo = 3
	procPIDFDSocketInfo   = 3
	socketFDInfoSize      = 792
	soiFamily             = 184
	soiKind               = 256
	sockInfoTCP           = 2
	insiFPort             = 264
	insiLPort             = 268
	insiFAddr             = 296
	insiLAddr             = 312
	tcpState              = 344
	tcpListen             = 1
	tcpEstablished        = 4
)

func socketAddr(info []byte, addr, port int) netip.AddrPort {
	ip := netip.AddrFrom16([16]byte(info[addr:]))
	// Darwin stores an IPv4 address in the last four bytes of in4in6_addr.
	if binary.LittleEndian.Uint32(info[soiFamily:]) == syscall.AF_INET {
		ip = netip.AddrFrom4([4]byte(info[addr+12:]))
	}
	return netip.AddrPortFrom(ip.Unmap(), binary.BigEndian.Uint16(info[port:]))
}

func bazelSockets(proc procInfo, server, client netip.AddrPort) (bool, error) {
	fds := make([]byte, 1024*fdInfoSize)
	for {
		n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, procInfoCallPIDInfo,
			uintptr(proc.PID), procPIDListFDs, 0, uintptr(unsafe.Pointer(&fds[0])), uintptr(len(fds)))
		if errno != 0 || n == 0 || n > uintptr(len(fds)) || n%fdInfoSize != 0 {
			return false, checkFDList
		}
		if int(n) < len(fds) {
			fds = fds[:n]
			break
		}
		if len(fds) >= 1<<20 {
			return false, checkFDLimit
		}
		fds = make([]byte, len(fds)*2)
	}
	var listening, accepted bool
	for ; len(fds) != 0; fds = fds[fdInfoSize:] {
		if binary.LittleEndian.Uint32(fds[4:]) != proxFDTypeSocket {
			continue
		}
		fd := binary.LittleEndian.Uint32(fds)
		var info [socketFDInfoSize]byte
		n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, procInfoCallPIDFDInfo,
			uintptr(proc.PID), procPIDFDSocketInfo, uintptr(fd), uintptr(unsafe.Pointer(&info[0])), socketFDInfoSize)
		if errno == syscall.EBADF {
			continue // Closed between listing and inspecting the descriptor.
		}
		if errno != 0 {
			return false, checkFDRead
		}
		if n != socketFDInfoSize {
			return false, checkFDSize
		}
		if binary.LittleEndian.Uint32(info[soiKind:]) != sockInfoTCP || socketAddr(info[:], insiLAddr, insiLPort) != server {
			continue
		}
		switch binary.LittleEndian.Uint32(info[tcpState:]) {
		case tcpListen:
			listening = true
		case tcpEstablished:
			if !client.IsValid() || socketAddr(info[:], insiFAddr, insiFPort) != client {
				return false, bazelrpc.ErrBusy
			}
			accepted = true
		}
	}
	if current, err := readProc(proc.PID); err != nil || current != proc {
		return false, checkServerChanged
	}
	if !listening {
		return false, checkListener
	}
	return accepted, nil
}
