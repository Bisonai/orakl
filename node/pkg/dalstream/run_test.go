package dalstream

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
func startRun(t *testing.T, read, write, idle, ping time.Duration) (Config, *fakeDAL) {
	t.Helper()
	oldRead, oldWrite, oldIdle := readTimeout, writeTimeout, idleTimeout
	readTimeout, writeTimeout, idleTimeout = read, write, idle

	fake := newFakeDAL("A-B")
	dal := httptest.NewServer(fake)
	cfg := testConfig()
	cfg.DALURL, cfg.Addr, cfg.MetricsAddr, cfg.PingInterval = dal.URL, freeAddr(t), freeAddr(t), ping
	cfg.WriteTimeout = 100 * time.Millisecond // the streams' own deadline: expires between their writes
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
		dal.Close()
		readTimeout, writeTimeout, idleTimeout = oldRead, oldWrite, oldIdle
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
	return cfg, fake
}

// openStreamAB opens a stream of A-B once dal-stream knows the symbol.
func openStreamAB(t *testing.T, cfg Config) *sseReader {
	t.Helper()
	var r *sseReader
	waitFor(t, 5*time.Second, "symbols", func() bool {
		r, _ = openStream(t, "http://"+cfg.Addr+"/stream?symbols=A-B", nil)
		return r != nil
	})
	return r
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
			cfg, _ := startRun(t, tc.read, time.Minute, tc.idle, time.Minute)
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

// Both servers close a client that sends requests but never reads the replies.
func TestNeverReadingClientClosed(t *testing.T) {
	cfg, _ := startRun(t, time.Minute, 300*time.Millisecond, time.Minute, time.Minute)
	for addr, path := range map[string]string{cfg.Addr: "/health", cfg.MetricsAddr: "/metrics"} {
		t.Run(path, func(t *testing.T) {
			conn, err := net.Dial("tcp", addr)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(4096))
			requests := strings.Repeat("GET "+path+" HTTP/1.1\r\nHost: dal\r\n\r\n", 1000)
			require.NoError(t, conn.SetWriteDeadline(time.Now().Add(20*time.Second)))
			for err == nil {
				_, err = io.WriteString(conn, requests)
			}
			require.NotErrorIs(t, err, os.ErrDeadlineExceeded, "connection not closed by the server")
		})
	}
}

// A stream silent for longer than every timeout still delivers the next price.
func TestSilentStreamGetsNextPrice(t *testing.T) {
	const timeout = 200 * time.Millisecond
	cfg, fake := startRun(t, timeout, timeout, timeout, time.Minute)
	r := openStreamAB(t, cfg)
	waitFor(t, 5*time.Second, "upstream subscription", func() bool { return fake.isSubscribed("A-B") })
	upstream := <-fake.connected
	for i, price := range []string{"100000000", "200000000"} {
		time.Sleep(4 * timeout)
		send(t, upstream, msg("A-B", price, int64(i+1)))
		// the first event may be an empty snapshot
		for {
			ev, ok := r.next(t, 5*time.Second)
			require.True(t, ok, "price %s not delivered", price)
			if _, ok := ev.Data.D["A-B"]; ok {
				break
			}
		}
	}
}

// A stream, silent for longer than every timeout between pings, is not cut.
func TestStreamOutlivesTimeouts(t *testing.T) {
	cfg, _ := startRun(t, 200*time.Millisecond, 200*time.Millisecond, 200*time.Millisecond, 600*time.Millisecond)
	r := openStreamAB(t, cfg)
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
