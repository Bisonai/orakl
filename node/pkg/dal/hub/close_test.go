package hub

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/dal/collector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
)

// onlyClient waits for h's single client.
func onlyClient(t *testing.T, h *Hub) *websocket.Conn {
	t.Helper()
	var client *websocket.Conn
	require.Eventually(t, func() bool {
		h.mu.RLock()
		defer h.mu.RUnlock()
		for c := range h.Clients {
			client = c
		}
		return client != nil
	}, 2*time.Second, 5*time.Millisecond)
	return client
}

// A client that stops in the middle of a frame is closed on every drop path.
func TestUnfinishedFrameClosed(t *testing.T) {
	cases := map[string]struct {
		sent int
		drop func(h *Hub, c *websocket.Conn) // nil: dropped by the handler, message over the read limit
	}{
		"handler returned": {33000, nil},
		"cleanup":          {100, func(h *Hub, _ *websocket.Conn) { h.cleanup() }},
		"dropClient":       {100, func(h *Hub, c *websocket.Conn) { h.dropClient(c, websocket.StatusPolicyViolation, "send queue full") }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := NewHub(map[string]struct{}{"A-B": {}})
			h.closeLimit = 500 * time.Millisecond
			h.Start(ctx, &collector.Collector{})
			srv := wsServer(t, h)

			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: dal\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n"+
				"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
			require.NoError(t, err)
			r := bufio.NewReader(conn)
			resp, err := http.ReadResponse(r, nil)
			require.NoError(t, err)
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
			client := onlyClient(t, h)

			const announced = 40000
			header := binary.BigEndian.AppendUint16([]byte{0x81, 0x80 | 126}, announced)
			frame := append(header, make([]byte, 4+announced)...) // zero mask
			if tc.drop != nil {
				// a whole message first: the handler gives up the read lock to
				// the close handshake, which then reads the unfinished frame
				tc.drop(h, client)
				_, err = conn.Write([]byte{0x81, 0x80 | 2, 0, 0, 0, 0, '{', '}'})
				require.NoError(t, err)
			}
			_, err = conn.Write(frame[:len(header)+4+tc.sent])
			require.NoError(t, err)

			// 20 s: more than the ~10 s a close handshake may take without closeLimit
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
			_, err = io.Copy(io.Discard, r)
			require.False(t, errors.Is(err, os.ErrDeadlineExceeded), "connection not closed by the server")
		})
	}
}

// A client that answers the close handshake gets the close code and reason.
func TestCloseCodeDelivered(t *testing.T) {
	cases := map[string]struct {
		act    func(ctx context.Context, h *Hub, c, peer *websocket.Conn) error
		code   websocket.StatusCode
		reason string
	}{
		"cleanup": {func(_ context.Context, h *Hub, _, _ *websocket.Conn) error { h.cleanup(); return nil }, websocket.StatusNormalClosure, ""},
		"dropClient": {func(_ context.Context, h *Hub, c, _ *websocket.Conn) error {
			h.dropClient(c, websocket.StatusPolicyViolation, "send queue full")
			return nil
		}, websocket.StatusPolicyViolation, "send queue full"},
		"message too big": {func(ctx context.Context, _ *Hub, _, peer *websocket.Conn) error {
			return peer.Write(ctx, websocket.MessageText, []byte(strings.Repeat("x", 40000)))
		}, websocket.StatusMessageTooBig, "read limited at 32769 bytes"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			h := NewHub(map[string]struct{}{"A-B": {}})
			h.Start(ctx, &collector.Collector{})
			srv := wsServer(t, h)
			peer, _, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):], nil)
			require.NoError(t, err)
			defer peer.CloseNow()

			require.NoError(t, tc.act(ctx, h, onlyClient(t, h), peer))
			_, _, err = peer.Read(ctx)
			var closeErr websocket.CloseError
			require.ErrorAs(t, err, &closeErr)
			assert.Equal(t, tc.code, closeErr.Code)
			assert.Equal(t, tc.reason, closeErr.Reason)
		})
	}
}
