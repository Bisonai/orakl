package wss

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"bisonai.com/orakl/node/pkg/utils/proxypool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A dial refused by the current proxy (e.g. the exchange blocks its IP, 403)
// moves the pool on, and the next dial goes through the next proxy.
func TestDialFailsOverToNextProxy(t *testing.T) {
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer blocked.Close()
	// a websocket server also serves proxy-style (absolute URI) requests
	working := newRecordingServer(t, nil)

	urls := []string{blocked.URL, working.URL}
	var pool *proxypool.Pool
	for i := 0; pool == nil || pool.Current() != blocked.URL; i++ {
		pool = proxypool.Get(fmt.Sprintf("ws/test-failover-%d", i), urls)
	}

	ws, err := NewWebsocketHelper(context.Background(),
		WithEndpoint("ws://exchange.invalid/stream"), WithProxyPool(pool))
	require.NoError(t, err)

	ctx := context.Background()
	assert.Error(t, ws.Dial(ctx))
	assert.Equal(t, working.URL, pool.Current())

	require.NoError(t, ws.Dial(ctx))
	assert.Equal(t, working.URL, pool.Current(), "a working proxy is kept")
	assert.NoError(t, ws.Close())
}
