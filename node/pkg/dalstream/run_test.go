package dalstream

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
}

// startRun runs Run with the given timeouts against a fake DAL serving A-B.
func startRun(t *testing.T, read, idle, ping time.Duration) Config {
	t.Helper()
	oldRead, oldIdle := readTimeout, idleTimeout
	readTimeout, idleTimeout = read, idle

	dal := httptest.NewServer(newFakeDAL("A-B"))
	cfg := testConfig()
	cfg.DALURL, cfg.Addr, cfg.MetricsAddr, cfg.PingInterval = dal.URL, freeAddr(t), freeAddr(t), ping
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
		dal.Close()
		readTimeout, idleTimeout = oldRead, oldIdle
	})
	for _, addr := range []string{cfg.Addr, cfg.MetricsAddr} {
		waitFor(t, 5*time.Second, addr, func() bool {
			conn, err := net.Dial("tcp", addr)
			if err == nil {
				_ = conn.Close()
			}
			return err == nil
		})
	}
	return cfg
}

// Both servers close an idle keep-alive connection and one whose announced body never arrives.
func TestHeldConnectionsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		read, idle time.Duration
		header     string
	}{
		"idle":            {time.Minute, 200 * time.Millisecond, ""},
		"unfinished body": {200 * time.Millisecond, time.Minute, "Content-Length: 100\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := startRun(t, tc.read, tc.idle, time.Minute)
			for addr, path := range map[string]string{cfg.Addr: "/health", cfg.MetricsAddr: "/version"} {
				conn, err := net.Dial("tcp", addr)
				require.NoError(t, err)
				defer conn.Close()
				_, err = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: dal\r\n"+tc.header+"\r\n")
				require.NoError(t, err)
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
				r := bufio.NewReader(conn)
				_, err = http.ReadResponse(r, nil)
				require.NoError(t, err, path)
				_, err = io.Copy(io.Discard, r)
				require.NoError(t, err, "%s: connection not closed by the server", path)
			}
		})
	}
}

// A stream, silent for longer than both timeouts between pings, is not cut.
func TestStreamOutlivesTimeouts(t *testing.T) {
	cfg := startRun(t, 200*time.Millisecond, 200*time.Millisecond, 600*time.Millisecond)
	var r *sseReader
	waitFor(t, 5*time.Second, "symbols", func() bool {
		r, _ = openStream(t, "http://"+cfg.Addr+"/stream?symbols=A-B", nil)
		return r != nil
	})
	for pings := 0; pings < 3; {
		select {
		case line := <-r.lines:
			if line == ": ping" {
				pings++
			}
		case _, ok := <-r.events:
			require.True(t, ok, "stream ended")
		case <-time.After(5 * time.Second):
			t.Fatal("no ping")
		}
	}
}
