package process

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"xcodequeue/internal/process/bazelrpc"
)

func TestBazelSocketBinding(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "[::1]:0"} {
		t.Run(address, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			listener, err := net.Listen("tcp", address)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			server := listener.Addr().(*net.TCPAddr).AddrPort()
			proc, err := readProc(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := bazelSockets(proc, server, netip.AddrPort{}); err != nil {
				t.Fatalf("listener: %v", err)
			}
			changed := proc
			changed.Start.Sec++
			if _, err := connectBazel(ctx, changed, server); !errors.Is(err, bazelrpc.ErrIdentity) || !errors.Is(err, checkServerChanged) {
				t.Errorf("different process: %v", err)
			}
			ch := make(chan net.Conn, 1)
			go func() {
				conn, _ := listener.Accept()
				ch <- conn
			}()
			client, err := connectBazel(ctx, proc, server)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			peer := <-ch
			if peer == nil {
				t.Fatal("missing peer")
			}
			defer peer.Close()
			if _, err := connectBazel(ctx, proc, server); !errors.Is(err, bazelrpc.ErrBusy) {
				t.Errorf("second client: %v", err)
			}
			if _, err := bazelSockets(proc, server, server); !errors.Is(err, bazelrpc.ErrBusy) {
				t.Errorf("different peer: %v", err)
			}
		})
	}
}
