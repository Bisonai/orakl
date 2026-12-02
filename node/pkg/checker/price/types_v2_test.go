package price

import (
	"encoding/json"
	"testing"
)

func TestDalFeedsResponseV2(t *testing.T) {
	var r dalFeedsResponseV2
	raw := `{"data":[{"symbol":"BTC-USDT","value":"6426575817343","aggregateTime":"1","proof":"0x","feedHash":"0x","decimals":8}],"missing":[]}`
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatal(err)
	}
	got := r.tickers()
	if len(got) != 1 || got[0] != (dalResponse{Symbol: "BTC-USDT", Value: "6426575817343", Decimals: "8"}) {
		t.Fatalf("tickers: %+v", got)
	}
}
