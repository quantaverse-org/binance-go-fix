package binance_go_fix

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

// Return EOF after the injected fault so a regression cannot spin on repeated resets.
type faultReader struct {
	prefix string
	err    error
	reads  int
}

func (r *faultReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 1 {
		return copy(p, r.prefix), r.err
	}
	return 0, io.EOF
}

func TestReadFailureRecovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      EncodingMode
		prefix    string
		err       error
		wantProbe bool
	}{
		{"FIX peer reset", EncodingModeFIX, "", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, false},
		{"FIX EOF", EncodingModeFIX, "", io.EOF, false},
		{"FIX idle timeout", EncodingModeFIX, "", os.ErrDeadlineExceeded, true},
		{"FIX partial begin string", EncodingModeFIX, "8=FI", os.ErrDeadlineExceeded, false},
		{"FIX timeout after header", EncodingModeFIX, "8=FIX.4.4\x019=5\x01", os.ErrDeadlineExceeded, false},
		{"SBE partial SOFH", EncodingModeSBE, "\x20", os.ErrDeadlineExceeded, false},
		{"SBE timeout after SOFH", EncodingModeFIXRequestSBEResponse, "\x20\x00\x00\x00\x50\xeb", os.ErrDeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, peer := net.Pipe()
			defer local.Close()
			defer peer.Close()
			source := &faultReader{prefix: tc.prefix, err: tc.err}
			c := &Client{
				config: NewClientConfig(nil, "test").WithEncodingMode(tc.mode).WithReconnectInterval(time.Hour).WithHeartbeatInterval(100 * time.Millisecond),
				conn:   tls.Client(local, &tls.Config{ServerName: "localhost"}),
				reader: bufio.NewReader(source),
				closed: make(chan struct{}),
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := peer.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			go c.handlingMessage(ctx)

			// Drain any probe's TLS handshake. With no handshake reply its read deadline expires.
			n, err := io.Copy(io.Discard, peer)
			cancel()
			select {
			case <-c.closed:
			case <-time.After(2 * time.Second):
				t.Fatal("read loop did not stop after cancellation")
			}
			if tc.wantProbe {
				// The first TLS write starts a handshake on our unconnected test session.
				if n == 0 || err != nil {
					t.Fatalf("idle connection received (%d, %v), want a probe write", n, err)
				}
			} else if n != 0 || err != nil || source.reads != 1 {
				t.Fatalf("peer read (%d, %v), source reads %d; want immediate close after the first read failure", n, err, source.reads)
			}
		})
	}
}
