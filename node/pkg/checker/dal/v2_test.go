package dal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCheckDalV2(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/feeds" || r.Header.Get("X-API-Key") != "key" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[
			{"symbol":"BTC-USDT","value":"1","aggregateTime":"1700000001500","proof":"p","feedHash":"h","decimals":8},
			{"symbol":"ETH-USDT","value":"1","aggregateTime":"1700000000000","proof":"p","feedHash":"h"}
		],"missing":[]}`))
	}))
	t.Cleanup(srv.Close)
	restAggregateTimestampGauge.Reset()

	if err := checkDal(restV2, srv.URL, "key", expectedOf("BTC-USDT", "ETH-USDT", "NEW-USDT"), map[string]struct{}{}); err != nil {
		t.Fatal(err)
	}
	if v := testutil.ToFloat64(restAggregateTimestampGauge.WithLabelValues(apiV2, "BTC-USDT")); v != 1700000001.5 {
		t.Fatalf("v2 BTC timestamp: got %v", v)
	}
	if n := testutil.CollectAndCount(restAggregateTimestampGauge); n != 2 {
		t.Fatalf("expected 2 v2 series, got %d", n)
	}
	if v := testutil.ToFloat64(restEmptyFeedsGauge.WithLabelValues(apiV2)); v != 1 {
		t.Fatalf("missing decimals counts as empty: got %v", v)
	}
	if v := testutil.ToFloat64(restMissingFeedsGauge.WithLabelValues(apiV2)); v != 1 {
		t.Fatalf("v2 missing feeds: got %v, want 1 (NEW-USDT)", v)
	}
	if v := testutil.ToFloat64(restLastSuccessGauge.WithLabelValues(apiV2)); v == 0 {
		t.Fatal("v2 last success not set")
	}
}

func wsMsg(t *testing.T, raw string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// Only v2 update events refresh a symbol's push time; snapshots and replies don't.
func TestHandleWsMessageV2(t *testing.T) {
	updateTimes.mu.Lock()
	clear(updateTimes.lastUpdates)
	updateTimes.mu.Unlock()
	ctx := context.Background()

	for _, raw := range []string{
		`{"id":1,"result":{"subscribed":["BTC-USDT"],"invalid":["FOO-USDT"]}}`,
		`{"id":null,"error":{"code":"invalid_request","message":"x"}}`,
		`{"event":"snapshot","data":{"symbol":"BTC-USDT","aggregateTime":"1000","decimals":8}}`,
	} {
		if err := handleWsMessageV2(ctx, wsMsg(t, raw)); err != nil {
			t.Fatal(err)
		}
	}
	if len(updateTimes.lastUpdates) != 0 {
		t.Fatalf("snapshot or reply recorded a push: %v", updateTimes.lastUpdates)
	}

	before := time.Now()
	if err := handleWsMessageV2(ctx, wsMsg(t, `{"event":"update","data":{"symbol":"BTC-USDT","aggregateTime":"1001","decimals":8}}`)); err != nil {
		t.Fatal(err)
	}
	if got, ok := updateTimes.lastUpdates["BTC-USDT"]; !ok || got.Before(before) {
		t.Fatalf("update not recorded: %v", updateTimes.lastUpdates)
	}
}

func TestWsV2URL(t *testing.T) {
	for in, want := range map[string]string{
		"ws://orakl-dal.orakl.svc.cluster.local/ws": "ws://orakl-dal.orakl.svc.cluster.local/v2/ws",
		"wss://dal.mainnet.orakl.network/ws":        "wss://dal.mainnet.orakl.network/v2/ws",
		"wss://dal.mainnet.orakl.network/ws/":       "wss://dal.mainnet.orakl.network/v2/ws",
		"wss://dal.mainnet.orakl.network/v2/ws":     "wss://dal.mainnet.orakl.network/v2/ws",
		"ws://orakl-dal/v2/ws/":                     "ws://orakl-dal/v2/ws",
	} {
		if got := wsV2URL(in); got != want {
			t.Errorf("wsV2URL(%q) = %q, want %q", in, got, want)
		}
	}
}
