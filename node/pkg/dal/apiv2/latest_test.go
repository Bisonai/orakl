package apiv2

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/dal/collector"
	dalcommon "bisonai.com/orakl/node/pkg/dal/common"
	"bisonai.com/orakl/node/pkg/dal/hub"
	"bisonai.com/orakl/node/pkg/dal/utils/keycache"
	"bisonai.com/orakl/node/pkg/dal/utils/keystore"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
)

// lowerSymbol is configured lower-case (like test feeds) and must be served as is.
const lowerSymbol = "test-aggregate"

func newLatestServer(t *testing.T) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	store, err := keystore.Open(ctx, filepath.Join(t.TempDir(), "dal.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Upsert(ctx, namedKey, keyDesc))

	data := func(symbol string) *dalcommon.OutgoingSubmissionData {
		return &dalcommon.OutgoingSubmissionData{Symbol: symbol, Value: "1", AggregateTime: "2", Proof: "0x", FeedHash: "0x", Decimals: "8"}
	}
	c := &collector.Collector{
		// otherSymbol is configured but has no data yet
		FeedHashes: map[string][]byte{testSymbol: nil, otherSymbol: nil, lowerSymbol: nil},
		Configs:    map[string]types.Config{testSymbol: {Name: testSymbol}, otherSymbol: {Name: otherSymbol}, lowerSymbol: {Name: lowerSymbol}},
		LatestData: map[string]*dalcommon.OutgoingSubmissionData{testSymbol: data(testSymbol), lowerSymbol: data(lowerSymbol), "AAA-USDT": data("AAA-USDT")},
	}
	srv := httptest.NewServer(NewServer(c, keycache.NewAPIKeyCache(time.Hour), store, hub.NewHub(nil)))
	t.Cleanup(srv.Close)
	return srv
}

func getJSON(t *testing.T, url string, out any) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("X-API-Key", namedKey)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	if out != nil {
		require.NoError(t, json.Unmarshal(body, out), string(body))
	}
	return resp.StatusCode, string(body)
}

func symbolsOf(data []dalcommon.OutgoingSubmissionData) []string {
	out := make([]string, len(data))
	for i, d := range data {
		out[i] = d.Symbol
	}
	return out
}

func TestLatestUnknownSymbolIsNotFound(t *testing.T) {
	srv := newLatestServer(t)
	for _, path := range []string{
		"/latest-data-feeds/" + testSymbol + ",NOPE-USDT",
		"/latest-data-feeds/" + otherSymbol, // configured, no data yet
		"/latest-data-feeds/transpose/NOPE-USDT",
	} {
		var body ErrorResponse
		status, _ := getJSON(t, srv.URL+path, &body)
		assert.Equal(t, http.StatusNotFound, status, path)
		assert.Contains(t, body.Error, "symbol not found", path)
	}
}

func TestLatestErrorsAreJSON(t *testing.T) {
	srv := newLatestServer(t)
	var body ErrorResponse
	status, _ := getJSON(t, srv.URL+"/latest-data-feeds/BADSYMBOL", &body)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body.Error, "wrong symbol format")

	resp, err := http.Get(srv.URL + "/symbols")
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	assert.Equal(t, "Unauthorized", body.Error)

	// unmatched route, with or without a key
	for _, key := range []string{"", namedKey} {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/no-such-route", nil)
		require.NoError(t, err)
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		_ = resp.Body.Close()
		assert.Equal(t, "not found", body.Error)
	}
}

func TestLatestParsesSymbols(t *testing.T) {
	srv := newLatestServer(t)
	var got []dalcommon.OutgoingSubmissionData
	// lower-cased, duplicated, spaced and empty entries; configured lower-case symbol kept as is
	status, _ := getJSON(t, srv.URL+"/latest-data-feeds/test-usdt,%20TEST-USDT,,"+lowerSymbol, &got)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []string{testSymbol, lowerSymbol}, symbolsOf(got))
}

func TestLatestUnstrictSkipsMissing(t *testing.T) {
	srv := newLatestServer(t)
	var got []dalcommon.OutgoingSubmissionData
	status, _ := getJSON(t, srv.URL+"/latest-data-feeds-unstrict/NOPE-USDT,"+testSymbol+","+otherSymbol, &got)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []string{testSymbol}, symbolsOf(got))
}

func TestLatestAllIsSorted(t *testing.T) {
	srv := newLatestServer(t)
	want := []string{"AAA-USDT", testSymbol, lowerSymbol}
	for i := 0; i < 5; i++ { // map order is random per call
		var got []dalcommon.OutgoingSubmissionData
		status, _ := getJSON(t, srv.URL+"/latest-data-feeds/all", &got)
		require.Equal(t, http.StatusOK, status)
		assert.Equal(t, want, symbolsOf(got))

		var bulk BulkResponse
		status, _ = getJSON(t, srv.URL+"/latest-data-feeds/transpose/all", &bulk)
		require.Equal(t, http.StatusOK, status)
		assert.Equal(t, want, bulk.Symbols)
	}
}

func activeWS() float64 {
	return testutil.ToFloat64(wsActiveConnections.WithLabelValues(keyDesc))
}

func dialWS(ctx context.Context, t *testing.T, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):]+"/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"X-API-Key": []string{namedKey}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

// A peer that stops answering pings is closed by the server.
func TestWebsocketPingClosesDeadPeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newPingServer(t, 50*time.Millisecond, 100*time.Millisecond)

	before := activeWS()
	dialWS(ctx, t, srv) // never reads, so never answers pings
	require.Eventually(t, func() bool { return activeWS() == before+1 }, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return activeWS() == before }, 2*time.Second, 10*time.Millisecond, "server kept the dead peer")
}

// A reading peer answers pings and stays connected.
func TestWebsocketPingKeepsLivePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newPingServer(t, 50*time.Millisecond, 500*time.Millisecond)

	before := activeWS()
	c := dialWS(ctx, t, srv)
	go func() { _, _, _ = c.Read(ctx) }() // answers pings
	require.Eventually(t, func() bool { return activeWS() == before+1 }, 2*time.Second, 10*time.Millisecond)
	time.Sleep(500 * time.Millisecond) // ~10 pings
	assert.Equal(t, before+1, activeWS(), "server closed a live peer")
}

func newPingServer(t *testing.T, interval, timeout time.Duration) *httptest.Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store, err := keystore.Open(ctx, filepath.Join(t.TempDir(), "dal.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Upsert(ctx, namedKey, keyDesc))

	h := hub.NewHub(map[string]struct{}{})
	h.Start(ctx, &collector.Collector{})
	server := NewServer(nil, keycache.NewAPIKeyCache(time.Hour), store, h)
	server.pingInterval, server.pingTimeout = interval, timeout
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	return srv
}
