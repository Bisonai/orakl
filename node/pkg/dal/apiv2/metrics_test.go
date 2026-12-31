package apiv2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/dal/collector"
	"bisonai.com/orakl/node/pkg/dal/hub"
	"bisonai.com/orakl/node/pkg/dal/utils/keycache"
	"bisonai.com/orakl/node/pkg/dal/utils/keystore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
)

const (
	namedKey   = "named-key"
	unnamedKey = "unnamed-key"
	keyDesc    = "metrics-test-client"
	testSymbol = "TEST-USDT"
)

func newTestServer(t *testing.T) *httptest.Server {
	srv, _ := newTestServerWithStore(t)
	return srv
}

func newTestServerWithStore(t *testing.T) (*httptest.Server, *keystore.Store) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	store, err := keystore.Open(ctx, filepath.Join(t.TempDir(), "dal.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Upsert(ctx, namedKey, keyDesc))
	require.NoError(t, store.Upsert(ctx, unnamedKey, ""))

	h := hub.NewHub(map[string]struct{}{testSymbol: {}})
	go h.Start(ctx, &collector.Collector{})

	srv := httptest.NewServer(NewServer(nil, keycache.NewAPIKeyCache(time.Hour), store, h))
	t.Cleanup(srv.Close)
	return srv, store
}

func get(t *testing.T, url, key string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func restCount(key, endpoint, status string) float64 {
	return testutil.ToFloat64(restRequestsTotal.WithLabelValues(key, endpoint, status))
}

func TestKeyLabel(t *testing.T) {
	assert.Equal(t, "alice", keyLabel("alice"))
	assert.Equal(t, UnnamedKeyLabel, keyLabel(""))
	assert.Equal(t, "key_unknown", keyLabel(UnknownKeyLabel))
	assert.Equal(t, "key_error", keyLabel(KeyStoreErrorLabel))
	assert.Equal(t, "key_unnamed", keyLabel(UnnamedKeyLabel))
	assert.Equal(t, "key_key_unknown", keyLabel("key_unknown"))
	assert.NotEqual(t, keyLabel(UnknownKeyLabel), keyLabel("key_unknown"))
}

func TestEndpointLabel(t *testing.T) {
	assert.Equal(t, "/v2/feeds", endpointLabel("GET /v2/feeds"))
	assert.Equal(t, "/v2/ws", endpointLabel("/v2/ws"))
	assert.Equal(t, OtherEndpointLabel, endpointLabel(""))
	assert.Equal(t, OtherEndpointLabel, endpointLabel("/"))
}

func TestRESTMetricsLabels(t *testing.T) {
	srv := newTestServer(t)

	symbolsOK := restCount(keyDesc, "/v2/symbols", "200")
	feedsBad := restCount(keyDesc, "/v2/feeds", "400")
	unauth := restCount(UnknownKeyLabel, "/v2/feeds", "401")
	unnamed := restCount(UnnamedKeyLabel, "/v2/symbols", "200")

	// twice: second hit is served from the key cache
	assert.Equal(t, 200, get(t, srv.URL+"/v2/symbols", namedKey))
	assert.Equal(t, 200, get(t, srv.URL+"/v2/symbols", namedKey))
	// query differs, route label is the same
	assert.Equal(t, 400, get(t, srv.URL+"/v2/feeds?symbols=BADSYMBOL", namedKey))
	assert.Equal(t, 401, get(t, srv.URL+"/v2/feeds?symbols=BTC-USDT", "wrong-key"))
	assert.Equal(t, 401, get(t, srv.URL+"/v2/feeds?symbols=ETH-USDT", ""))
	assert.Equal(t, 200, get(t, srv.URL+"/v2/symbols", unnamedKey))

	assert.Equal(t, symbolsOK+2, restCount(keyDesc, "/v2/symbols", "200"))
	assert.Equal(t, feedsBad+1, restCount(keyDesc, "/v2/feeds", "400"))
	assert.Equal(t, unauth+2, restCount(UnknownKeyLabel, "/v2/feeds", "401"))
	assert.Equal(t, unnamed+1, restCount(UnnamedKeyLabel, "/v2/symbols", "200"))

	// raw key never used as a label value
	assert.Zero(t, restCount(namedKey, "/v2/symbols", "200"))
}

func TestRESTMetricsUnmatchedRoute(t *testing.T) {
	srv := newTestServer(t)

	notFound := restCount(keyDesc, OtherEndpointLabel, "404")
	unknownNotFound := restCount(UnknownKeyLabel, OtherEndpointLabel, "404")

	// unmatched routes (the "/" catch-all also takes wrong methods) are 404 with or without a valid key
	assert.Equal(t, 404, get(t, srv.URL+"/no-such-route", namedKey))
	assert.Equal(t, 404, get(t, srv.URL+"/wp-login.php", ""))
	assert.Equal(t, 404, get(t, srv.URL+"/wp-login.php", "wrong-key"))
	resp, err := http.Post(srv.URL+"/v2/symbols", "application/json", nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	assert.Equal(t, notFound+1, restCount(keyDesc, OtherEndpointLabel, "404"))
	assert.Equal(t, unknownNotFound+3, restCount(UnknownKeyLabel, OtherEndpointLabel, "404"))
}

func TestKeyStoreErrorIsUnavailable(t *testing.T) {
	srv, store := newTestServerWithStore(t)
	require.NoError(t, store.Close())

	before := restCount(KeyStoreErrorLabel, "/v2/symbols", "503")
	assert.Equal(t, 503, get(t, srv.URL+"/v2/symbols", namedKey))
	assert.Equal(t, before+1, restCount(KeyStoreErrorLabel, "/v2/symbols", "503"))
}

func TestHealthAndMetricsNotCounted(t *testing.T) {
	srv := newTestServer(t)

	before := testutil.CollectAndCount(restRequestsTotal)
	assert.Equal(t, 200, get(t, srv.URL+"/", ""))
	assert.Equal(t, 200, get(t, srv.URL+"/metrics", ""))
	assert.Equal(t, 200, get(t, srv.URL+"/metrics?x=1", ""))
	assert.Equal(t, before, testutil.CollectAndCount(restRequestsTotal))
}

func TestWebsocketMetrics(t *testing.T) {
	srv := newTestServer(t)
	ctx := context.Background()

	conns := testutil.ToFloat64(wsConnectionsTotal.WithLabelValues(keyDesc))
	subs := testutil.ToFloat64(wsSubscriptionsTotal.WithLabelValues(keyDesc))

	c, _, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):]+"/v2/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"X-API-Key": []string{namedKey}},
	})
	require.NoError(t, err)

	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(`{"id":1,"method":"SUBSCRIBE","params":["`+testSymbol+`","UNKNOWN-USDT"]}`)))

	// repeat subscription is not counted again
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(`{"id":2,"method":"SUBSCRIBE","params":["`+testSymbol+`"]}`)))

	assert.Eventually(t, func() bool {
		return testutil.ToFloat64(wsSubscriptionsTotal.WithLabelValues(keyDesc)) == subs+1
	}, 2*time.Second, 10*time.Millisecond, "only the new, valid subscription is counted")
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, subs+1, testutil.ToFloat64(wsSubscriptionsTotal.WithLabelValues(keyDesc)))
	assert.Equal(t, conns+1, testutil.ToFloat64(wsConnectionsTotal.WithLabelValues(keyDesc)))
	assert.Equal(t, float64(1), testutil.ToFloat64(wsActiveConnections.WithLabelValues(keyDesc)))

	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
	assert.Eventually(t, func() bool {
		return testutil.ToFloat64(wsActiveConnections.WithLabelValues(keyDesc)) == 0
	}, 2*time.Second, 10*time.Millisecond)
}

func TestWebsocketUnauthorized(t *testing.T) {
	srv := newTestServer(t)
	_, resp, err := websocket.Dial(context.Background(), "ws"+srv.URL[len("http"):]+"/v2/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"X-API-Key": []string{"wrong-key"}},
	})
	assert.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func durationCount(t *testing.T, endpoint, status string) uint64 {
	t.Helper()
	var m dto.Metric
	require.NoError(t, restRequestDuration.WithLabelValues(endpoint, status).(prometheus.Metric).Write(&m))
	return m.GetHistogram().GetSampleCount()
}

func TestRESTDuration(t *testing.T) {
	srv, store := newTestServerWithStore(t)

	for _, c := range []struct {
		path, key, endpoint, status string
	}{
		{"/v2/symbols", namedKey, "/v2/symbols", "200"},
		{"/v2/symbols", "", "/v2/symbols", "401"},
		{"/no-such-route", "", OtherEndpointLabel, "404"},
	} {
		before := durationCount(t, c.endpoint, c.status)
		get(t, srv.URL+c.path, c.key)
		// observed after the response is written
		assert.Eventually(t, func() bool { return durationCount(t, c.endpoint, c.status) == before+1 }, 2*time.Second, 5*time.Millisecond, "%+v", c)
	}

	require.NoError(t, store.Close())
	before := durationCount(t, "/v2/feeds", "503")
	get(t, srv.URL+"/v2/feeds", unnamedKey)
	assert.Eventually(t, func() bool { return durationCount(t, "/v2/feeds", "503") == before+1 }, 2*time.Second, 5*time.Millisecond)
}

func TestWebsocketHandshakeFailures(t *testing.T) {
	srv, store := newTestServerWithStore(t)
	failures := func(reason string) float64 {
		return testutil.ToFloat64(wsHandshakeFailuresTotal.WithLabelValues(reason))
	}
	rejected := testutil.CollectAndCount(wsRejectedTotal)
	unauthorized, storeError := failures(reasonUnauthorized), failures(reasonKeyStoreError)

	assert.Equal(t, 401, get(t, srv.URL+"/v2/ws", ""))
	assert.Equal(t, 401, get(t, srv.URL+"/v2/ws", "wrong-key"))
	assert.Eventually(t, func() bool { return failures(reasonUnauthorized) == unauthorized+2 }, 2*time.Second, 5*time.Millisecond)

	require.NoError(t, store.Close())
	assert.Equal(t, 503, get(t, srv.URL+"/v2/ws", namedKey))
	assert.Eventually(t, func() bool { return failures(reasonKeyStoreError) == storeError+1 }, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, unauthorized+2, failures(reasonUnauthorized))

	// the connection-limit metric keeps its meaning
	assert.Equal(t, rejected, testutil.CollectAndCount(wsRejectedTotal))
}
