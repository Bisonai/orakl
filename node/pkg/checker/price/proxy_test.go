package price

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The Binance request goes through the configured proxy (plain HTTP to the
// proxy, absolute http:// target URL).
func TestBinanceTickersUseProxy(t *testing.T) {
	var gotURL string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.String()
		_, _ = w.Write([]byte(`[{"symbol":"BTCUSDT","bidPrice":"1","askPrice":"3"}]`))
	}))
	defer proxy.Close()

	a := &App{proxies: []string{proxy.URL}}
	tickers, err := a.getBinanceTickers()
	if err != nil {
		t.Fatal(err)
	}
	if gotURL != "http://api.binance.com/api/v3/ticker/bookTicker" {
		t.Fatalf("request not via proxy, proxy saw %q", gotURL)
	}
	if len(tickers) != 1 || tickers[0].Symbol != "BTCUSDT" {
		t.Fatalf("unexpected tickers: %+v", tickers)
	}
}
