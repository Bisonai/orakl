package dalstream

import "testing"

// handleMessage applies v2 snapshot and update events (numeric decimals) and
// never applies replies or errors.
func TestHandleMessageV2(t *testing.T) {
	h := newTestHub(t, testConfig(), "BTC-USDT")
	u := NewUpstream(testConfig(), h)

	for _, raw := range []string{
		`{"id":1,"result":{"subscribed":["BTC-USDT"],"invalid":["FOO-USDT"]}}`,
		`{"id":null,"error":{"code":"invalid_request","message":"invalid JSON message"}}`,
		`not json`,
	} {
		u.handleMessage([]byte(raw))
	}
	if len(h.latest) != 0 {
		t.Fatalf("reply or error applied: %v", h.latest)
	}

	u.handleMessage([]byte(`{"event":"snapshot","data":{"symbol":"BTC-USDT","value":"6141018000000","aggregateTime":"1000","proof":"0x","feedHash":"0x","decimals":8}}`))
	if e := h.latest["BTC-USDT"]; e == nil || e.price != "61410.18" || e.aggTime != 1000 {
		t.Fatalf("snapshot not applied: %+v", e)
	}
	u.handleMessage([]byte(`{"event":"update","data":{"symbol":"BTC-USDT","value":"6141118000000","aggregateTime":"1400","proof":"0x","feedHash":"0x","decimals":8}}`))
	if e := h.latest["BTC-USDT"]; e.price != "61411.18" || e.aggTime != 1400 {
		t.Fatalf("update not applied: %+v", e)
	}
}
