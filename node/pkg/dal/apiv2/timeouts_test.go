package apiv2

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/dal/collector"
	dalcommon "bisonai.com/orakl/node/pkg/dal/common"
	"bisonai.com/orakl/node/pkg/dal/hub"
	"bisonai.com/orakl/node/pkg/dal/utils/keycache"
	"bisonai.com/orakl/node/pkg/dal/utils/keystore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

// startServer runs Start with short timeouts (read bounds headers and body) and returns its address.
// testSymbol's proof is proof.
func startServer(t *testing.T, read, idle time.Duration, proof string) string {
	t.Helper()
	oldReadHeader, oldRead, oldIdle := readHeaderTimeout, readTimeout, idleTimeout
	readHeaderTimeout, readTimeout, idleTimeout = read, read, idle

	ctx, cancel := context.WithCancel(context.Background())
	store, err := keystore.Open(ctx, filepath.Join(t.TempDir(), "dal.db"))
	require.NoError(t, err)
	require.NoError(t, store.Upsert(ctx, namedKey, keyDesc))
	data := feed(testSymbol, "100", "8")
	data.Proof = proof
	c := &collector.Collector{
		FeedHashes: map[string][]byte{testSymbol: nil},
		Configs:    map[string]types.Config{testSymbol: {Name: testSymbol}},
		LatestData: map[string]*dalcommon.OutgoingSubmissionData{testSymbol: data},
	}
	h := hub.NewHub(map[string]struct{}{testSymbol: {}})
	h.Start(ctx, c)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	require.NoError(t, l.Close())
	done := make(chan error, 1)
	go func() {
		done <- Start(ctx, WithPort(port), WithCollector(c), WithHub(h), WithKeyCache(keycache.NewAPIKeyCache(time.Hour)), WithKeyStore(store))
	}()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
		_ = store.Close()
		readHeaderTimeout, readTimeout, idleTimeout = oldReadHeader, oldRead, oldIdle
	})

	addr := "127.0.0.1:" + port
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	return addr
}

func dialTCP(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// requireClosed fails unless the server closes conn within 5 s.
func requireClosed(t *testing.T, conn net.Conn, r io.Reader) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err := io.Copy(io.Discard, r)
	require.NoError(t, err, "connection not closed by the server")
}

func getFeeds(t *testing.T, conn net.Conn) {
	t.Helper()
	_, err := io.WriteString(conn, "GET /v2/feeds HTTP/1.1\r\nHost: dal\r\nX-API-Key: "+namedKey+"\r\n\r\n")
	require.NoError(t, err)
}

func readFeeds(t *testing.T, r *bufio.Reader) {
	t.Helper()
	resp, err := http.ReadResponse(r, nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
}

func TestUnfinishedHeadersClosed(t *testing.T) {
	addr := startServer(t, 200*time.Millisecond, time.Minute, "0xp")
	for name, sent := range map[string]string{"nothing sent": "", "headers never end": "GET /v2/feeds HTTP/1.1\r\nHost: dal\r\n"} {
		t.Run(name, func(t *testing.T) {
			conn := dialTCP(t, addr)
			_, err := io.WriteString(conn, sent)
			require.NoError(t, err)
			requireClosed(t, conn, conn)
		})
	}
}

func TestIdleKeepAliveClosed(t *testing.T) {
	addr := startServer(t, time.Minute, 200*time.Millisecond, "0xp")
	conn := dialTCP(t, addr)
	r := bufio.NewReader(conn)
	getFeeds(t, conn)
	readFeeds(t, r)
	requireClosed(t, conn, r)
}

// A request whose announced body never arrives is closed, with or without a valid key.
func TestUnfinishedBodyClosed(t *testing.T) {
	addr := startServer(t, 200*time.Millisecond, time.Minute, "0xp")
	for _, framing := range []string{"Content-Length: 100", "Transfer-Encoding: chunked"} {
		for _, target := range []string{"/", "/version", "/nope", "/v2/symbols", "/v2/feeds\nX-API-Key: " + namedKey} {
			path, header, _ := strings.Cut(target, "\n")
			if header != "" {
				header += "\r\n"
			}
			t.Run(framing+" "+path, func(t *testing.T) {
				conn := dialTCP(t, addr)
				_, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: dal\r\n"+header+framing+"\r\n\r\n")
				require.NoError(t, err)
				requireClosed(t, conn, conn)
			})
		}
	}
}

// net/http's ReadTimeout does not cancel a handler that outlives it, and the
// connection stays reusable.
func TestSlowHandlerNotCancelled(t *testing.T) {
	s := newV2Server(t)
	s.server.mux.HandleFunc("GET /v2/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			w.WriteHeader(http.StatusInternalServerError)
		case <-time.After(900 * time.Millisecond):
		}
	})
	srv := httptest.NewUnstartedServer(s.server)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()
	for name, body := range map[string]string{"no body": "", "body": "Content-Length: 2\r\n\r\n{}"} {
		t.Run(name, func(t *testing.T) {
			conn := dialTCP(t, srv.Listener.Addr().String())
			r := bufio.NewReader(conn)
			if body == "" {
				body = "\r\n"
			}
			for range 2 {
				_, err := io.WriteString(conn, "GET /v2/slow HTTP/1.1\r\nHost: dal\r\nX-API-Key: "+namedKey+"\r\n"+body)
				require.NoError(t, err)
				readFeeds(t, r)
			}
		})
	}
}

// A keep-alive connection idle for longer than readHeaderTimeout is still reusable.
func TestKeepAliveReusedAfterReadHeaderTimeout(t *testing.T) {
	addr := startServer(t, 300*time.Millisecond, time.Minute, "0xp")
	conn := dialTCP(t, addr)
	r := bufio.NewReader(conn)
	getFeeds(t, conn)
	readFeeds(t, r)
	time.Sleep(900 * time.Millisecond)
	getFeeds(t, conn)
	readFeeds(t, r)
}

// Neither timeout bounds a response: a client slow to read a large body gets all of it.
func TestSlowResponseOutlivesTimeouts(t *testing.T) {
	proof := strings.Repeat("x", 8<<20) // more than the socket buffers hold
	addr := startServer(t, 300*time.Millisecond, 300*time.Millisecond, proof)
	conn := dialTCP(t, addr)
	require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(64<<10))
	getFeeds(t, conn)
	time.Sleep(900 * time.Millisecond)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	// not decoded: slow under -race
	n, err := io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	assert.Greater(t, n, int64(len(proof)))
}

// A silent /v2/ws connection outlives both timeouts and still works.
func TestWebsocketOutlivesTimeouts(t *testing.T) {
	addr := startServer(t, 300*time.Millisecond, 300*time.Millisecond, "0xp")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+addr+"/v2/ws", &websocket.DialOptions{HTTPHeader: http.Header{"X-API-Key": []string{namedKey}}})
	require.NoError(t, err)
	defer c.CloseNow()

	for id := 1; id <= 2; id++ {
		time.Sleep(900 * time.Millisecond)
		require.NoError(t, wsjson.Write(ctx, c, map[string]any{"id": id, "method": hub.MethodListSubscriptions}))
		var reply dalcommon.ReplyV2
		require.NoError(t, wsjson.Read(ctx, c, &reply))
		assert.Equal(t, strconv.Itoa(id), string(reply.ID))
	}
}

// A SUBSCRIBE sent together with the upgrade request, so before the connection
// is registered in the hub, is answered.
func TestSubscribeSentWithUpgrade(t *testing.T) {
	addr := startServer(t, 10*time.Second, time.Minute, "0xp")
	conn := dialTCP(t, addr)
	payload := `{"id":7,"method":"SUBSCRIBE","params":["` + testSymbol + `"]}`
	frame := string([]byte{0x81, 0x80 | byte(len(payload)), 0, 0, 0, 0}) + payload // text, masked with 0
	_, err := io.WriteString(conn, "GET /v2/ws HTTP/1.1\r\nHost: dal\r\nX-API-Key: "+namedKey+
		"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"+frame)
	require.NoError(t, err)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	for _, want := range []string{`"subscribed":["` + testSymbol + `"]`, `"event":"snapshot"`} {
		msg, err := r.ReadString('\n') // wsjson ends each message with a newline
		require.NoError(t, err)
		assert.Contains(t, msg, want)
	}
}

func setWriteStallTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := writeStallTimeout
	writeStallTimeout = d
	t.Cleanup(func() { writeStallTimeout = old }) // after startServer's cleanup
}

// A client that sends requests but never reads the replies is closed, without a key too.
func TestNeverReadingClientClosed(t *testing.T) {
	setWriteStallTimeout(t, 200*time.Millisecond)
	addr := startServer(t, time.Minute, time.Minute, strings.Repeat("x", 1<<20))
	for name, header := range map[string]string{"/metrics": "", "/v2/feeds": "X-API-Key: " + namedKey + "\r\n"} {
		t.Run(name, func(t *testing.T) {
			conn := dialTCP(t, addr)
			require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(64<<10))
			request := "GET " + name + " HTTP/1.1\r\nHost: dal\r\n" + header + "\r\n"
			_, err := io.WriteString(conn, strings.Repeat(request, 2000))
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				_, err := io.WriteString(conn, request)
				return err != nil
			}, 10*time.Second, 20*time.Millisecond, "connection not closed by the server")
		})
	}
}

// A client that reads slowly but steadily gets the whole response, however
// long it takes, and can reuse the connection.
func TestSlowReaderNotClosed(t *testing.T) {
	setWriteStallTimeout(t, time.Second)
	proof := strings.Repeat("x", 16<<20)
	addr := startServer(t, time.Minute, time.Minute, proof)
	conn := dialTCP(t, addr)
	require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(64<<10))
	r := bufio.NewReader(conn)
	getFeeds(t, conn)
	start := time.Now()
	resp, err := http.ReadResponse(r, nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	var n int64
	for err == nil {
		var m int64
		m, err = io.CopyN(io.Discard, resp.Body, 256<<10)
		n += m
		time.Sleep(50 * time.Millisecond)
	}
	require.ErrorIs(t, err, io.EOF)
	assert.Greater(t, n, int64(len(proof)))
	assert.Greater(t, time.Since(start), 2*writeStallTimeout)

	getFeeds(t, conn)
	readFeeds(t, r)
}

// Many reverse proxies reuse idle upstream connections for up to 2 min; closing first would fail the request sent on one.
func TestIdleTimeoutOutlivesProxyKeepAlive(t *testing.T) {
	assert.Greater(t, idleTimeout, 2*time.Minute)
}
