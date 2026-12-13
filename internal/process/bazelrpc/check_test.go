package bazelrpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func testRecord(address string) []byte {
	// ServerInfo for PID 42 with synthetic request/response values.
	return []byte("\x08\x2a\x12" + string(byte(len(address))) + address + "\x1a\x03req\x22\x03res")
}

func TestRecordScope(t *testing.T) {
	for _, address := range []string{"127.0.0.1:8001", "[::1]:4000"} {
		s, err := Parse(testRecord(address), 42)
		if err != nil || s.Address().String() != address {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{"", "127.0.0.1:0", "[::1%lo0]:1", "[::]:9", "127.0.0.2:1",
		"localhost:9", "0.0.0.0:1", "192.0.2.1:1", "example.org:10", "127.0.0.1:90/foo"} {
		if _, err := Parse(testRecord(address), 42); !errors.Is(err, ErrIdentity) {
			t.Errorf("accepted %q", address)
		}
	}
	record := testRecord("127.0.0.1:4000")
	if _, err := Parse(record, 43); err == nil {
		t.Error("accepted a different PID")
	}
	for i := range len(record) {
		if _, err := Parse(record[:i], 42); err == nil {
			t.Fatalf("accepted truncation at byte %d", i)
		}
	}
	for _, bad := range [][]byte{
		append(bytes.Clone(record), 8, 42), append(bytes.Clone(record), 0x7f),
		append(bytes.Clone(record), 0, 0), append(bytes.Clone(record), 0x80, 0x01),
		bytes.ReplaceAll(record, []byte("res"), []byte("req")),
		bytes.Repeat([]byte{0xff}, 4097), {8, 128}, {18, 255, 255, 255, 255, 127},
	} {
		if _, err := Parse(bad, 42); err == nil {
			t.Error("malformed server record was accepted")
		}
	}
}

func frame(s string) string {
	b := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(s)))
	return string(b) + s
}

const (
	auth = "\x0a\x03res"
	pid  = "\x12\x0342\n"
	done = "\x20\x01"
)

func TestCommandResult(t *testing.T) {
	s, err := Parse(testRecord("127.0.0.1:6001"), 42)
	if err != nil {
		t.Fatal(err)
	}
	good := frame(auth+"\x32\x02id") + frame(auth+pid) + frame(auth+done)
	if err := s.result([]byte(good)); err != nil {
		t.Fatal(err)
	}
	chunks := frame(auth+"\x12\x014") + frame(auth+"\x12\x022\n"+done)
	if err := s.result([]byte(chunks)); err != nil {
		t.Fatal("split PID", err)
	}
	for i := range len(good) {
		if err := s.result([]byte(good[:i])); err == nil {
			t.Fatalf("accepted a truncated reply at %d", i)
		}
	}
	for _, busy := range []string{"\x28\x09", "\x28\x09\x4a\x02\x0a\x00"} {
		if err := s.result([]byte(frame(auth + done + busy))); !errors.Is(err, ErrBusy) {
			t.Error("a busy server must refuse", err)
		}
	}
	for name, body := range map[string]string{
		"wrong pid":        frame(auth + "\x12\x0343\n" + done),
		"extra output":     frame(auth+pid) + frame(auth+pid+done),
		"wrong identity":   frame("\x0a\x03req" + pid + done),
		"missing identity": frame(pid) + frame(auth+done),
		"missing pid":      frame(auth + done),
		"exec request":     frame(auth + pid + done + "\x42\x00"),
		"failure detail":   frame(auth + pid + done + "\x4a\x00"),
		"overlong status":  frame(auth + pid + done + "\x28\x80\x00"),
		"shutdown":         frame(auth + pid + done + "\x38\x01"),
		"failed":           frame(auth + pid + done + "\x28\x01"),
		"duplicate finish": frame(auth + pid + done + done),
		"trailing frame":   good + frame(auth),
		"invalid finish":   frame(auth + pid + "\x20\x02"),
		"compressed":       "\x01" + good[1:],
		"invalid length":   "\x00\xff\xff\xff\xff",
		"wrong wire type":  frame(auth + pid + "\x22\x01\x01"),
	} {
		if err := s.result([]byte(body)); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestReplyDiagnosticDoesNotIncludePayloads(t *testing.T) {
	s, err := Parse(testRecord("127.0.0.1:6001"), 42)
	if err != nil {
		t.Fatal(err)
	}
	for raw, code := range map[string]string{
		"":                                     "command_incomplete",
		"not a message":                        "command_frame",
		frame("\x0a\x07private" + pid + done):  "command_identity",
		frame(auth + "\x12\x07private" + done): "command_pid",
		frame(auth + done + "\x28\x01" + "\x1a\x07private"): "command_exit",
	} {
		err := s.result([]byte(raw))
		if !errors.Is(err, ErrReply) || ReplyCode(err) != code || RecordedReplyCode(err.Error()) != code || strings.Contains(err.Error(), "private") {
			t.Errorf("expected a redacted %s refusal, got %v", code, err)
		}
	}
	if got := RecordedReplyCode(ErrReply.Error() + " [bazel:private-path]"); got != "command_reply" {
		t.Fatalf("unexpected stored category %q", got)
	}
}

func localCommandServer(t *testing.T, handler http.HandlerFunc) (Server, net.Conn) {
	t.Helper()
	h := httptest.NewUnstartedServer(handler)
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	h.Config.Protocols = &protocols
	h.Start()
	t.Cleanup(h.Close)
	s, err := Parse(testRecord(h.Listener.Addr().String()), 42)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", s.address.String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return s, conn
}

func TestOnlyOneFixedNonblockingCommand(t *testing.T) {
	for _, test := range []struct {
		name, status string
		code         int
		failure      string
	}{
		{"success", "0", http.StatusOK, ""},
		{"no trailers", "", http.StatusOK, "command_status"},
		{"rpc error", "7", http.StatusOK, "command_status"},
		{"redirect", "0", http.StatusTemporaryRedirect, "command_headers"},
		{"http error", "0", http.StatusNotFound, "command_headers"},
		{"oversize", "0", http.StatusOK, "command_size"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, conn := localCommandServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor != 2 || r.Method != "POST" || r.URL.Path != "/command_server.CommandServer/Run" ||
					r.Header.Get("Content-Type") != "application/grpc" || r.Header.Get("Te") != "trailers" {
					t.Error("unexpected RPC")
				}
				body, err := io.ReadAll(r.Body)
				// No command-line options from the caller, no block_for_lock, no startup options.
				want := frame("\x0a\x03req\x12\x04info\x12\x09--nofetch\x12\x0aserver_pid\x22\x0aXcodeQueue")
				if err != nil || string(body) != want {
					t.Error("unexpected request body")
				}
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Trailer", "Grpc-Status")
				w.WriteHeader(test.code)
				if test.name == "oversize" {
					io.WriteString(w, strings.Repeat(frame(auth), 7000))
				}
				io.WriteString(w, frame(auth+pid+done))
				if test.status != "" {
					w.Header().Set("Grpc-Status", test.status)
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := s.Check(ctx, conn); (err == nil) != (test.failure == "") || err != nil && (!errors.Is(err, ErrReply) || ReplyCode(err) != test.failure) {
				t.Fatalf("got %v, expected %q", err, test.failure)
			}
		})
	}
}

func TestWrongConnectionAndTimeout(t *testing.T) {
	other, conn := localCommandServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached the wrong peer")
	})
	other.address = netip.AddrPortFrom(other.address.Addr(), other.address.Port()+1)
	if err := other.Check(t.Context(), conn); !errors.Is(err, ErrIdentity) {
		t.Fatal("accepted the wrong peer", err)
	}
	s, conn := localCommandServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
			t.Error("request was not cancelled")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer cancel()
	if err := s.Check(ctx, conn); err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("accepted an incomplete request or ignored cancellation")
	}
}
