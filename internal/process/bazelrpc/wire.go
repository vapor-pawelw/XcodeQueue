// Package bazelrpc implements one nonblocking info server_pid request on
// an already connected, verified local Bazel command server. It cannot
// launch, replace, stop or select a server, or execute arbitrary commands.
package bazelrpc

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"
)

// The wire definitions are in Bazel's src/main/protobuf/command_server.proto.
// XQ builds offline with the Go standard library. The three messages used
// here have a small flat subset in common across Bazel 7 through 9. Accept
// only its single-byte tags, singular fields and two wire types. Unknown
// fields (including an execution request) cannot contribute to clearance.
const (
	varint = 0
	blob   = 2
)

type fields struct {
	number [10]uint64
	data   [10][]byte
}

func (f *fields) parse(raw []byte, schema ...byte) bool {
	var seen uint16
	for len(raw) != 0 {
		tag := raw[0]
		n := tag >> 3
		if n == 0 || int(n) >= len(f.data) || int(n) > len(schema) || seen&(1<<n) != 0 || tag&7 != schema[n-1] {
			return false
		}
		seen |= 1 << n
		v, size := binary.Uvarint(raw[1:])
		if size <= 0 || size > 1 && raw[size] == 0 {
			return false
		}
		raw = raw[1+size:]
		if tag&7 == varint {
			f.number[n] = v
		} else {
			if v > uint64(len(raw)) {
				return false
			}
			f.data[n], raw = raw[:v], raw[v:]
		}
	}
	return true
}

// Server is scoped to a single observation. Never print it, persist it,
// or pass its connection data to another process.
type Server struct {
	pid      int
	address  netip.AddrPort
	request  string
	response string
}

var (
	ErrIdentity = errors.New("Bazel did not match its local server record")
	ErrBusy     = errors.New("Bazel is serving another client")
	ErrReply    = errors.New("Bazel did not confirm the command lock and server PID")
)

// Parse reads ServerInfo from the verified output base. No hostname,
// resolver, proxy, interface zone or non-loopback endpoint is allowed.
func Parse(data []byte, pid int) (Server, error) {
	var f fields
	if pid <= 1 || len(data) > 4096 || !f.parse(data, varint, blob, blob, blob) ||
		f.number[1] != uint64(pid) || len(f.data[3]) == 0 || len(f.data[4]) == 0 ||
		bytes.Equal(f.data[3], f.data[4]) {
		return Server{}, ErrIdentity
	}
	addr, err := netip.ParseAddrPort(string(f.data[2]))
	if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" ||
		(addr.Addr() != netip.IPv6Loopback() && addr.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1})) {
		return Server{}, ErrIdentity
	}
	return Server{pid, addr, string(f.data[3]), string(f.data[4])}, nil
}

func (s Server) Address() netip.AddrPort { return s.address }

// RunRequest. Omission of field 3 (block_for_lock) specifies false.
// No client environment, startup options, or repository arguments.
func (s Server) requestFrame() []byte {
	frame := make([]byte, 5)
	put := func(field byte, value string) {
		frame = append(frame, field<<3|blob)
		frame = binary.AppendUvarint(frame, uint64(len(value)))
		frame = append(frame, value...)
	}
	put(1, s.request)
	put(2, "info")
	put(2, "--nofetch")
	put(2, "server_pid")
	put(4, "XcodeQueue")
	binary.BigEndian.PutUint32(frame[1:], uint32(len(frame)-5))
	return frame
}

// RunResponse is a stream. Only a complete, successful command with
// exactly the expected PID on stdout can clear a server.
func (s Server) result(raw []byte) error {
	want := []byte(strconv.Itoa(s.pid) + "\n")
	finished := false
	for len(raw) > 0 {
		if finished || len(raw) < 5 || raw[0] != 0 {
			return commandFrame
		}
		size := binary.BigEndian.Uint32(raw[1:5])
		raw = raw[5:]
		var f fields
		if uint64(size) > uint64(len(raw)) ||
			!f.parse(raw[:size], blob, blob, blob, varint, varint, blob, varint, blob, blob) ||
			f.number[4] > 1 || f.number[7] != 0 || f.data[8] != nil {
			return commandFrame
		}
		if subtle.ConstantTimeCompare(f.data[1], []byte(s.response)) != 1 {
			return commandIdentity
		}
		finished = f.number[4] == 1
		if finished && f.number[5] == 9 {
			return ErrBusy
		}
		// A FailureDetail may accompany the busy exit above. Never
		// interpret a response containing one as a success.
		if f.number[5] != 0 || f.data[9] != nil {
			return commandExit
		}
		if !bytes.HasPrefix(want, f.data[2]) {
			return commandPID
		}
		want = want[len(f.data[2]):]
		raw = raw[size:]
	}
	if !finished {
		return commandIncomplete
	}
	if len(want) != 0 {
		return commandPID
	}
	return nil
}
