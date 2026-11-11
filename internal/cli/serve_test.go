package cli

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"
)

// startTestHTTPServer serves a trivial handler through newHTTPServer on a
// loopback port, with the given timeouts in force.
func startTestHTTPServer(t *testing.T, readHeader, idle time.Duration) string {
	t.Helper()
	oldRH, oldIdle := readHeaderTimeout, idleTimeout
	readHeaderTimeout, idleTimeout = readHeader, idle
	t.Cleanup(func() { readHeaderTimeout, idleTimeout = oldRH, oldIdle })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newHTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

// waitClosed reads until the server closes the connection and fails if
// that takes longer than limit.
func waitClosed(t *testing.T, r io.Reader, conn net.Conn, limit time.Duration) {
	t.Helper()
	start := time.Now()
	conn.SetReadDeadline(start.Add(limit))
	_, err := io.Copy(io.Discard, r)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("connection still open after %v", limit)
	}
	// nil (clean EOF) or a reset both mean the server hung up.
}

// A connection that never sends a request is closed by ReadHeaderTimeout.
func TestServerClosesSilentConnection(t *testing.T) {
	addr := startTestHTTPServer(t, 200*time.Millisecond, time.Minute)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitClosed(t, conn, conn, 3*time.Second)
}

// A keep-alive connection left idle after a request is closed by
// IdleTimeout (ReadHeaderTimeout is long here, so it cannot be what fired).
func TestServerClosesIdleKeepAlive(t *testing.T) {
	addr := startTestHTTPServer(t, time.Minute, 200*time.Millisecond)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Close {
		t.Fatalf("want a 200 keep-alive response, got %d close=%v", resp.StatusCode, resp.Close)
	}
	waitClosed(t, br, conn, 3*time.Second)
}

// The timeouts that would cut off a long stream or upload stay unset.
func TestServerHasNoWholeRequestTimeouts(t *testing.T) {
	srv := newHTTPServer(http.NotFoundHandler())
	if srv.ReadTimeout != 0 || srv.WriteTimeout != 0 {
		t.Fatalf("ReadTimeout=%v WriteTimeout=%v, want both 0", srv.ReadTimeout, srv.WriteTimeout)
	}
	if srv.ReadHeaderTimeout != 10*time.Second || srv.IdleTimeout != 120*time.Second {
		t.Fatalf("ReadHeaderTimeout=%v IdleTimeout=%v", srv.ReadHeaderTimeout, srv.IdleTimeout)
	}
}
