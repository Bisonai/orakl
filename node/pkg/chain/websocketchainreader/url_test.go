package websocketchainreader

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fakeKey = "FAKEKEY0123456789"

// Misconfigured URLs, each holding an API key where an error could quote it.
var malformedUrls = map[string]string{
	"no scheme":           "host.invalid/v3/" + fakeKey,
	"missing colon":       "wss//host.invalid/v3/" + fakeKey,
	"no scheme slashes":   "//host.invalid/v3/" + fakeKey,
	"bare key":            fakeKey,
	"long path":           strings.Repeat("segment/", 16) + fakeKey,
	"key as ws port":      "wss://host.invalid:" + fakeKey + "/",
	"key as http port":    "https://host.invalid:" + fakeKey + "/",
	"control character":   "wss://host.invalid/v3/" + fakeKey + "\x7f",
	"opaque ws":           "wss:host.invalid/v3/" + fakeKey,
	"opaque http":         "http:host.invalid/v3/" + fakeKey,
	"other scheme":        "ftp://host.invalid/v3/" + fakeKey,
	"leading white space": " wss://host.invalid/v3/" + fakeKey,
}

func assertNoKey(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	assert.NotContains(t, strings.ToLower(err.Error()), strings.ToLower(fakeKey))
}

// Neither the error of the first dial, which is logged, nor the one the feeds
// get (and log) on every redial may hold the key.
func TestMalformedUrlKeepsKeySecret(t *testing.T) {
	dialers := map[string]func(string) dialFunc{
		"evm":  func(u string) dialFunc { return wantChain(dialEvm(u), ethereumChainId) },
		"kaia": func(u string) dialFunc { return wantChain(dialKaia(u), kaiaChainId) },
		"base": func(u string) dialFunc { return dialEth(u, baseChainId) },
	}
	for dialerName, dialer := range dialers {
		for urlName, rawurl := range malformedUrls {
			t.Run(dialerName+"/"+urlName, func(t *testing.T) {
				dial := dialer(rawurl)
				_, err := dial(context.Background())
				assertNoKey(t, err)

				c := connectChain("chain", dial, dial)
				defer c.Close()
				require.IsType(t, &redialClient{}, c)
				allowRedial(c)
				_, err = c.BlockNumber(context.Background())
				assertNoKey(t, err)
			})
		}
	}
}

func TestHideUrlParseError(t *testing.T) {
	_, err := url.Parse("wss://host.invalid:" + fakeKey + "/")
	assertNoKey(t, hideUrl(err))
}

// Calls after a dial over http quote no URL either.
func TestCallErrorKeepsKeySecret(t *testing.T) {
	for name, dialer := range map[string]func(string) chainDialer{"evm": dialEvm, "kaia": dialKaia} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
			}))
			defer s.Close()
			c, _, err := dialer(s.URL + "/v3/" + fakeKey)(context.Background())
			require.NoError(t, err)
			defer c.Close()
			s.Close()
			_, err = c.BlockNumber(context.Background())
			assertNoKey(t, err)
		})
	}
}

// http endpoints cannot subscribe, but reads on the four required chains work.
func TestRequiredChainsReadOverHttp(t *testing.T) {
	serve := func(chainId string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				return
			}
			result := chainId
			if strings.HasSuffix(req.Method, "_blockNumber") {
				result = "0x7"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}))
		t.Cleanup(s.Close)
		return s.URL
	}

	c, err := New(
		WithEthWebsocketUrl(serve("0x1")),
		WithKaiaWebsocketUrl(serve("0x2019")),
		WithBSCWebsocketUrl(strings.Replace(serve("0x38"), "http", "HTTP", 1)),
		WithPolygonWebsocketUrl(serve("0x89")),
	)
	require.NoError(t, err)
	defer c.Close()
	for _, chainType := range []BlockchainType{Ethereum, Kaia, BSC, Polygon} {
		_, redialing := c.client(chainType).(*redialClient)
		assert.False(t, redialing)
		block, err := c.BlockNumber(context.Background(), chainType)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(7), block)
	}
}
