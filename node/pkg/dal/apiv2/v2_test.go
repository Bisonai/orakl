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
	"bisonai.com/orakl/node/pkg/dal/history"
	"bisonai.com/orakl/node/pkg/dal/hub"
	"bisonai.com/orakl/node/pkg/dal/utils/keycache"
	"bisonai.com/orakl/node/pkg/dal/utils/keystore"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

type v2Server struct {
	srv    *httptest.Server
	server *ServerV2
	hub    *hub.Hub
	// stream of testSymbol; send to broadcast an update
	stream chan *dalcommon.OutgoingSubmissionData
}

func feed(symbol, value, decimals string) *dalcommon.OutgoingSubmissionData {
	return &dalcommon.OutgoingSubmissionData{Symbol: symbol, Value: value, AggregateTime: "1700000000000", Proof: "0xp", FeedHash: "0xf", Decimals: decimals}
}

// newV2Server: testSymbol and lowerSymbol have data, otherSymbol is configured
// without data.
func newV2Server(t *testing.T) *v2Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	store, err := keystore.Open(ctx, filepath.Join(t.TempDir(), "dal.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Upsert(ctx, namedKey, keyDesc))

	stream := make(chan *dalcommon.OutgoingSubmissionData, 10)
	c := &collector.Collector{
		FeedHashes: map[string][]byte{testSymbol: nil, otherSymbol: nil, lowerSymbol: nil},
		Configs:    map[string]types.Config{testSymbol: {Name: testSymbol}, otherSymbol: {Name: otherSymbol}, lowerSymbol: {Name: lowerSymbol}},
		LatestData: map[string]*dalcommon.OutgoingSubmissionData{
			testSymbol:  feed(testSymbol, "100", "8"),
			lowerSymbol: feed(lowerSymbol, "7", "6"),
		},
		OutgoingStream: map[string]chan *dalcommon.OutgoingSubmissionData{testSymbol: stream},
	}
	h := hub.NewHub(map[string]struct{}{testSymbol: {}, otherSymbol: {}, lowerSymbol: {}})
	h.Start(ctx, c)
	server := NewServer(c, keycache.NewAPIKeyCache(time.Hour), store, h)
	srv := httptest.NewServer(server)
	t.Cleanup(srv.Close)
	return &v2Server{srv: srv, server: server, hub: h, stream: stream}
}

func getV2(t *testing.T, url, key string, out any) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"), url)
	if out != nil {
		require.NoError(t, json.Unmarshal(body, out), string(body))
	}
	return resp.StatusCode, string(body)
}

func errorOf(t *testing.T, body string) dalcommon.ErrorV2 {
	t.Helper()
	var e ErrorResponseV2
	require.NoError(t, json.Unmarshal([]byte(body), &e), body)
	return e.Error
}

type latestRows struct {
	Data    []dalcommon.FeedV2 `json:"data"`
	Missing []string           `json:"missing"`
}

func TestV2Symbols(t *testing.T) {
	s := newV2Server(t)
	var got struct {
		Data []string `json:"data"`
	}
	status, _ := getV2(t, s.srv.URL+"/v2/symbols", namedKey, &got)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []string{otherSymbol, testSymbol, lowerSymbol}, got.Data)
}

func TestV2LatestAll(t *testing.T) {
	s := newV2Server(t)
	var got latestRows
	status, body := getV2(t, s.srv.URL+"/v2/latest-data-feeds", namedKey, &got)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []dalcommon.FeedV2{
		{Symbol: testSymbol, Value: "100", AggregateTime: "1700000000000", Proof: "0xp", FeedHash: "0xf", Decimals: 8},
		{Symbol: lowerSymbol, Value: "7", AggregateTime: "1700000000000", Proof: "0xp", FeedHash: "0xf", Decimals: 6},
	}, got.Data)
	assert.Equal(t, []string{}, got.Missing)
	assert.Contains(t, body, `"decimals":8`, "decimals is a number")
	assert.Contains(t, body, `"missing":[]`)
}

func TestV2LatestStrictAndPartial(t *testing.T) {
	s := newV2Server(t)

	// strict: every unknown or data-less symbol listed
	status, body := getV2(t, s.srv.URL+"/v2/latest-data-feeds?symbols="+testSymbol+",NOPE-USDT,"+otherSymbol, namedKey, nil)
	require.Equal(t, http.StatusNotFound, status)
	e := errorOf(t, body)
	assert.Equal(t, codeSymbolNotFound, e.Code)
	assert.Equal(t, []string{otherSymbol, "NOPE-USDT"}, e.Symbols)

	// partial: known ones returned, rest in missing
	var got latestRows
	status, _ = getV2(t, s.srv.URL+"/v2/latest-data-feeds?partial=true&symbols=nope-usdt,test-usdt,"+testSymbol, namedKey, &got)
	require.Equal(t, http.StatusOK, status)
	require.Len(t, got.Data, 1)
	assert.Equal(t, testSymbol, got.Data[0].Symbol)
	assert.Equal(t, []string{"NOPE-USDT"}, got.Missing)
}

func TestV2LatestColumnar(t *testing.T) {
	s := newV2Server(t)
	var got struct {
		Data    ColumnarV2 `json:"data"`
		Missing []string   `json:"missing"`
	}
	status, _ := getV2(t, s.srv.URL+"/v2/latest-data-feeds?format=columnar", namedKey, &got)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []string{testSymbol, lowerSymbol}, got.Data.Symbols)
	assert.Equal(t, []string{"100", "7"}, got.Data.Values)
	assert.Equal(t, []int{8, 6}, got.Data.Decimals)
	assert.Equal(t, []string{}, got.Missing)
}

func TestV2Errors(t *testing.T) {
	s := newV2Server(t)
	cases := []struct {
		path, key string
		status    int
		code      string
	}{
		{"/v2/latest-data-feeds?symbols=BADSYMBOL", namedKey, 400, codeInvalidSymbol},
		{"/v2/latest-data-feeds?symbols=", namedKey, 400, codeInvalidSymbol},
		{"/v2/latest-data-feeds?format=xml", namedKey, 400, codeInvalidParameter},
		{"/v2/latest-data-feeds?partial=maybe", namedKey, 400, codeInvalidParameter},
		{"/v2/latest-data-feeds", "", 401, codeUnauthorized},
		{"/v2/latest-data-feeds", "wrong-key", 401, codeUnauthorized},
		{"/v2/nope", namedKey, 404, codeNotFound},
		{"/v2/nope", "", 404, codeNotFound},
		{"/v2/history", namedKey, 503, codeHistoryDisabled},
	}
	for _, c := range cases {
		status, body := getV2(t, s.srv.URL+c.path, c.key, nil)
		assert.Equal(t, c.status, status, c.path)
		assert.Equal(t, c.code, errorOf(t, body).Code, c.path)
	}

	// v1 keeps its error format
	_, body := getV2(t, s.srv.URL+"/latest-data-feeds/all", "", nil)
	assert.JSONEq(t, `{"error":"Unauthorized"}`, body)
}

func TestV2History(t *testing.T) {
	srv, h := newHistoryServer(t, true)
	hour := time.Now().Truncate(time.Hour)
	h.Record(testSymbol, 3, "6", hour.Add(-5*time.Minute))
	require.NoError(t, h.Flush(context.Background()))

	var got struct {
		Data map[string]SeriesV2 `json:"data"`
	}
	status, _ := getV2(t, srv.URL+"/v2/history?symbols="+testSymbol+",eth-usdt", namedKey, &got)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, map[string]SeriesV2{
		testSymbol:  {Decimals: 6, Points: []history.Point{{Time: hour.Add(-5 * time.Minute).UnixMilli(), Value: "3"}}},
		otherSymbol: {Decimals: 8, Points: []history.Point{}},
	}, got.Data)

	status, _ = getV2(t, srv.URL+"/v2/history?range=7d&step=1h", namedKey, &got)
	require.Equal(t, http.StatusOK, status)
	assert.Len(t, got.Data, 2, "no symbols = all")

	status, body := getV2(t, srv.URL+"/v2/history?symbols=NOPE-USDT", namedKey, nil)
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, codeSymbolNotFound, errorOf(t, body).Code)
	status, body = getV2(t, srv.URL+"/v2/history?range=1y", namedKey, nil)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, codeInvalidParameter, errorOf(t, body).Code)
}

func TestV2RESTMetricsLabel(t *testing.T) {
	s := newV2Server(t)
	before := restCount(keyDesc, "/v2/latest-data-feeds", "200")
	getV2(t, s.srv.URL+"/v2/latest-data-feeds", namedKey, nil)
	assert.Equal(t, before+1, restCount(keyDesc, "/v2/latest-data-feeds", "200"))
}

// wsMsg is any /v2/ws server message.
type wsMsg struct {
	ID     json.RawMessage    `json:"id"`
	Result json.RawMessage    `json:"result"`
	Error  *dalcommon.ErrorV2 `json:"error"`
	Event  string             `json:"event"`
	Data   dalcommon.FeedV2   `json:"data"`
}

func dialV2(ctx context.Context, t *testing.T, s *v2Server, path string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctx, "ws"+s.srv.URL[len("http"):]+path, &websocket.DialOptions{
		HTTPHeader: http.Header{"X-API-Key": []string{namedKey}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

func send(ctx context.Context, t *testing.T, c *websocket.Conn, raw string) {
	t.Helper()
	require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(raw)))
}

func recv(ctx context.Context, t *testing.T, c *websocket.Conn) wsMsg {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var m wsMsg
	require.NoError(t, wsjson.Read(readCtx, c, &m))
	return m
}

func TestV2WebSocketProtocol(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newV2Server(t)
	c := dialV2(ctx, t, s, "/v2/ws")
	unsubBefore := testutil.ToFloat64(wsRequestsTotal.WithLabelValues(keyDesc, "UNSUBSCRIBE", resultOK))

	// reply first, then one snapshot per new symbol with data
	send(ctx, t, c, `{"id":1,"method":"SUBSCRIBE","params":["test-usdt","FOO-USDT","`+otherSymbol+`"]}`)
	m := recv(ctx, t, c)
	assert.JSONEq(t, `1`, string(m.ID))
	assert.JSONEq(t, `{"subscribed":["`+otherSymbol+`","`+testSymbol+`"],"invalid":["FOO-USDT"]}`, string(m.Result))
	m = recv(ctx, t, c)
	assert.Equal(t, dalcommon.EventSnapshot, m.Event)
	assert.Equal(t, dalcommon.FeedV2{Symbol: testSymbol, Value: "100", AggregateTime: "1700000000000", Proof: "0xp", FeedHash: "0xf", Decimals: 8}, m.Data)
	assert.Empty(t, m.ID, "data messages carry no id")

	// live update
	s.stream <- feed(testSymbol, "101", "8")
	m = recv(ctx, t, c)
	assert.Equal(t, dalcommon.EventUpdate, m.Event)
	assert.Equal(t, "101", m.Data.Value)

	// resubscribe: in subscribed, no new snapshot; string id echoed
	send(ctx, t, c, `{"id":"a","method":"SUBSCRIBE","params":["`+testSymbol+`"]}`)
	m = recv(ctx, t, c)
	assert.JSONEq(t, `"a"`, string(m.ID))
	assert.JSONEq(t, `{"subscribed":["`+testSymbol+`"],"invalid":[]}`, string(m.Result))

	send(ctx, t, c, `{"id":2,"method":"LIST_SUBSCRIPTIONS"}`)
	m = recv(ctx, t, c)
	assert.JSONEq(t, `{"subscriptions":["`+otherSymbol+`","`+testSymbol+`"]}`, string(m.Result))

	// bad messages: error reply, connection stays open
	send(ctx, t, c, `not json`)
	m = recv(ctx, t, c)
	assert.JSONEq(t, `null`, string(m.ID))
	require.NotNil(t, m.Error)
	assert.Equal(t, codeInvalidRequest, m.Error.Code)
	send(ctx, t, c, `{"id":3,"method":"PING"}`)
	m = recv(ctx, t, c)
	assert.JSONEq(t, `3`, string(m.ID))
	require.NotNil(t, m.Error)
	assert.Contains(t, m.Error.Message, "unknown method: PING")
	send(ctx, t, c, `{"id":{"x":1},"method":"LIST_SUBSCRIPTIONS"}`)
	m = recv(ctx, t, c)
	require.NotNil(t, m.Error)
	assert.Contains(t, m.Error.Message, "id must be")

	// unsubscribe stops updates
	send(ctx, t, c, `{"id":4,"method":"UNSUBSCRIBE","params":["`+testSymbol+`","NOPE-USDT"]}`)
	m = recv(ctx, t, c)
	assert.JSONEq(t, `{"unsubscribed":["`+testSymbol+`"]}`, string(m.Result))
	s.stream <- feed(testSymbol, "102", "8")
	send(ctx, t, c, `{"id":5,"method":"LIST_SUBSCRIPTIONS"}`)
	m = recv(ctx, t, c)
	assert.JSONEq(t, `5`, string(m.ID), "no update delivered after unsubscribe")
	assert.JSONEq(t, `{"subscriptions":["`+otherSymbol+`"]}`, string(m.Result))

	assert.Equal(t, unsubBefore+1, testutil.ToFloat64(wsRequestsTotal.WithLabelValues(keyDesc, "UNSUBSCRIBE", resultOK)))
}

// v1 /ws clients keep the v1 message format next to v2 clients.
func TestV1AndV2ClientsTogether(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newV2Server(t)
	v2c := dialV2(ctx, t, s, "/v2/ws")
	v1c := dialV2(ctx, t, s, "/ws")

	send(ctx, t, v2c, `{"id":1,"method":"SUBSCRIBE","params":["`+testSymbol+`"]}`)
	recv(ctx, t, v2c) // reply
	recv(ctx, t, v2c) // snapshot
	send(ctx, t, v1c, `{"method":"SUBSCRIBE","params":["submission@`+testSymbol+`"]}`)
	readCtx, rc := context.WithTimeout(ctx, 2*time.Second)
	defer rc()
	var snap dalcommon.OutgoingSubmissionData
	require.NoError(t, wsjson.Read(readCtx, v1c, &snap)) // v1 snapshot
	assert.Equal(t, "8", snap.Decimals)

	s.stream <- feed(testSymbol, "200", "8")
	m := recv(ctx, t, v2c)
	assert.Equal(t, dalcommon.EventUpdate, m.Event)
	assert.Equal(t, 8, m.Data.Decimals)
	var v1 dalcommon.OutgoingSubmissionData
	require.NoError(t, wsjson.Read(readCtx, v1c, &v1))
	assert.Equal(t, dalcommon.OutgoingSubmissionData{Symbol: testSymbol, Value: "200", AggregateTime: "1700000000000", Proof: "0xp", FeedHash: "0xf", Decimals: "8"}, v1)
}

// /ws and /v2/ws share the per-key connection limit; refusal on /v2/ws is a v2 error.
func TestV2WebSocketSharedLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := newV2Server(t)
	s.server.wsMaxPerKey = 1
	dialV2(ctx, t, s, "/ws")

	_, resp, err := websocket.Dial(ctx, "ws"+s.srv.URL[len("http"):]+"/v2/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"X-API-Key": []string{namedKey}},
	})
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	var e ErrorResponseV2
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&e))
	assert.Equal(t, codeTooManyConnections, e.Error.Code)
}
