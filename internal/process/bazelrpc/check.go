package bazelrpc

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
)

// net/http caches this flag at process start. Frame tracing can print the
// raw local protocol, so never send a probe when tracing was enabled.
var traceFrames = strings.Contains(os.Getenv("GODEBUG"), "http2debug=2")

// Check takes ownership of a connection whose server end the caller has
// verified belongs to the expected JVM. Use that socket exactly once. A
// reconnect, redirect or proxy could reach an entirely different process.
func (s Server) Check(ctx context.Context, conn net.Conn) error {
	defer conn.Close()
	remote, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok || !s.address.IsValid() || remote.AddrPort() != s.address {
		return ErrIdentity
	}
	if traceFrames || ctx.Err() != nil {
		return ErrReply
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return ErrReply
		}
	}

	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	var used atomic.Bool
	tr := &http.Transport{
		Protocols:              &protocols,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16 << 10,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used.Swap(true) {
				return nil, ErrIdentity
			}
			return conn, nil
		},
	}
	defer tr.CloseIdleConnections()
	url := "http://" + s.address.String() + "/command_server.CommandServer/Run"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(s.requestFrame()))
	if err != nil {
		return ErrReply
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return ErrReply
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/grpc" ||
		len(resp.Header.Values("Grpc-Status")) != 0 {
		return ErrReply
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	status := resp.Trailer.Values("Grpc-Status")
	if err != nil || len(raw) > limit || len(status) != 1 || status[0] != "0" || ctx.Err() != nil {
		return ErrReply
	}
	return s.result(raw)
}
