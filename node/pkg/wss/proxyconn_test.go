package wss

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A handshake refused through a proxy (e.g. 403 = IP blocked) must not leave
// its connection open at the proxy until the proxy's idle timeout.
func TestRefusedDialClosesProxyConnection(t *testing.T) {
	var open atomic.Int64
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	proxy.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	proxy.Start()
	defer proxy.Close()

	ws, err := NewWebsocketHelper(context.Background(),
		WithEndpoint("ws://exchange.invalid/stream"), WithProxyUrl(proxy.URL))
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		assert.Error(t, ws.Dial(context.Background()))
	}
	assert.Eventually(t, func() bool { return open.Load() == 0 }, 2*time.Second, 20*time.Millisecond,
		"refused dials left %d proxy connections open", open.Load())
}
