package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/dal/collector"
	"bisonai.com/orakl/node/pkg/dal/hub"
	"bisonai.com/orakl/node/pkg/dal/utils/keycache"
	"bisonai.com/orakl/node/pkg/dal/utils/keystore"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
)

func newLimitServer(t *testing.T, maxPerKey int) (*httptest.Server, *keystore.Store) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store, err := keystore.Open(ctx, filepath.Join(t.TempDir(), "dal.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Upsert(ctx, namedKey, keyDesc))
	require.NoError(t, store.Upsert(ctx, unnamedKey, ""))

	h := hub.NewHub(map[string]struct{}{})
	h.Start(ctx, &collector.Collector{})
	server := NewServer(nil, keycache.NewAPIKeyCache(time.Hour), store, h)
	server.wsMaxPerKey = maxPerKey
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	return srv, store
}

// dialKey dials /v2/ws with key; on refusal it returns the HTTP status and error body.
func dialKey(ctx context.Context, t *testing.T, srv *httptest.Server, key string) (*websocket.Conn, int, string) {
	t.Helper()
	c, resp, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):]+"/v2/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"X-API-Key": []string{key}},
	})
	if err != nil {
		require.NotNil(t, resp, err)
		var body ErrorResponseV2
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return nil, resp.StatusCode, body.Error.Message
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c, http.StatusSwitchingProtocols, ""
}

func TestWebsocketLimitPerKey(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, _ := newLimitServer(t, 2)
	rejected := testutil.ToFloat64(wsRejectedTotal.WithLabelValues(keyDesc))

	first, status, _ := dialKey(ctx, t, srv, namedKey)
	require.Equal(t, http.StatusSwitchingProtocols, status)
	_, status, _ = dialKey(ctx, t, srv, namedKey)
	require.Equal(t, http.StatusSwitchingProtocols, status)

	_, status, msg := dialKey(ctx, t, srv, namedKey)
	assert.Equal(t, http.StatusTooManyRequests, status)
	assert.Contains(t, msg, "max 2")
	assert.Equal(t, rejected+1, testutil.ToFloat64(wsRejectedTotal.WithLabelValues(keyDesc)))

	// another key has its own budget
	_, status, _ = dialKey(ctx, t, srv, unnamedKey)
	assert.Equal(t, http.StatusSwitchingProtocols, status)

	// a closed connection frees its slot
	require.NoError(t, first.Close(websocket.StatusNormalClosure, ""))
	require.Eventually(t, func() bool {
		c, status, _ := dialKey(ctx, t, srv, namedKey)
		if c != nil {
			_ = c.CloseNow()
		}
		return status == http.StatusSwitchingProtocols
	}, 5*time.Second, 50*time.Millisecond)
}

func TestWebsocketNoLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, _ := newLimitServer(t, 0)
	for i := 0; i < DefaultWSMaxConnectionsPerKey+2; i++ {
		_, status, _ := dialKey(ctx, t, srv, namedKey)
		require.Equal(t, http.StatusSwitchingProtocols, status, "connection %d", i)
	}
}

// A rejected key is answered from memory: with the store gone it stays 401,
// while a key never seen needs the store (503).
func TestInvalidKeyCached(t *testing.T) {
	srv, store := newLimitServer(t, DefaultWSMaxConnectionsPerKey)
	assert.Equal(t, http.StatusUnauthorized, get(t, srv.URL+"/v2/symbols", "wrong-key"))

	require.NoError(t, store.Close())
	assert.Equal(t, http.StatusUnauthorized, get(t, srv.URL+"/v2/symbols", "wrong-key"))
	assert.Equal(t, http.StatusServiceUnavailable, get(t, srv.URL+"/v2/symbols", "other-wrong-key"))
}
