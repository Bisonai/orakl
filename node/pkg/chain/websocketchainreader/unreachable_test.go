package websocketchainreader

import (
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

const testAddress = "0x0000000000000000000000000000000000000001"

// endpoint is a fake websocket RPC node.
type endpoint struct {
	chainId string // hex

	down          atomic.Bool  // refuses the handshake
	hangHandshake bool         // never answers the handshake
	mute          bool         // connects, never answers a call
	gate          func()       // runs before the handshake
	open          atomic.Int32 // connections currently open
}

func (e *endpoint) serve(t *testing.T) string {
	stop := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if e.hangHandshake {
			<-stop
			return
		}
		if e.gate != nil {
			e.gate()
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		e.open.Add(1)
		defer e.open.Add(-1)
		defer func() { _ = conn.CloseNow() }()
		for {
			var req struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			if wsjson.Read(r.Context(), conn, &req) != nil {
				return
			}
			if e.mute {
				continue
			}
			namespace, method, _ := strings.Cut(req.Method, "_")
			var result any = e.chainId
			switch method {
			case "blockNumber":
				result = "0x7"
			case "subscribe":
				result = "0x1"
			}
			if wsjson.Write(r.Context(), conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) != nil {
				return
			}
			if method != "subscribe" {
				continue
			}
			if wsjson.Write(r.Context(), conn, map[string]any{
				"jsonrpc": "2.0",
				"method":  namespace + "_subscription",
				"params": map[string]any{"subscription": "0x1", "result": map[string]any{
					"address":          testAddress,
					"topics":           []string{},
					"data":             "0x",
					"blockNumber":      "0x8",
					"transactionHash":  "0x" + strings.Repeat("0", 64),
					"logIndex":         "0x0",
					"transactionIndex": "0x0",
					"blockHash":        "0x" + strings.Repeat("0", 64),
				}},
			}) != nil {
				return
			}
		}
	}))
	t.Cleanup(s.Close)
	t.Cleanup(func() { close(stop) }) // before s.Close, which waits for handlers
	return "ws" + strings.TrimPrefix(s.URL, "http")
}

var chains = []struct {
	name      string
	chainType BlockchainType
	chainId   string
	hexId     string
	option    func(string) ChainReaderOption
}{
	{"ethereum", Ethereum, ethereumChainId, "0x1", WithEthWebsocketUrl},
	{"kaia", Kaia, kaiaChainId, "0x2019", WithKaiaWebsocketUrl},
	{"bsc", BSC, bscChainId, "0x38", WithBSCWebsocketUrl},
	{"polygon", Polygon, polygonChainId, "0x89", WithPolygonWebsocketUrl},
	{"base", Base, baseChainId, "0x2105", WithBaseWebsocketUrl},
	{"arbitrum", Arbitrum, arbitrumChainId, "0xa4b1", WithArbitrumWebsocketUrl},
}

// newReader builds a reader over one endpoint per chain, set up by configure.
func newReader(t *testing.T, configure func(chain string, e *endpoint)) (*ChainReader, []*endpoint) {
	t.Helper()
	endpoints := make([]*endpoint, len(chains))
	opts := []ChainReaderOption{WithRetryInterval(time.Millisecond)}
	for i, chain := range chains {
		endpoints[i] = &endpoint{chainId: chain.hexId}
		configure(chain.name, endpoints[i])
		opts = append(opts, chain.option(endpoints[i].serve(t)))
	}
	c, err := New(opts...)
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return c, endpoints
}

func expectedChainTypes() map[string]BlockchainType {
	want := map[string]BlockchainType{}
	for _, chain := range chains {
		want[chain.chainId] = chain.chainType
	}
	return want
}

// expireRedialInterval lets the next use dial again.
func expireRedialInterval(c *ChainReader, chainType BlockchainType) {
	if r, ok := c.client(chainType).(*redialClient); ok {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.lastDial = time.Time{}
	}
}

// One chain down at boot: the others work, and its reads and subscriptions
// start once the endpoint is back.
func TestNewWithOneChainDown(t *testing.T) {
	for i, down := range chains {
		t.Run(down.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c, endpoints := newReader(t, func(chain string, e *endpoint) { e.down.Store(chain == down.name) })
			assert.Equal(t, expectedChainTypes(), c.ChainIdToChainType)

			for _, other := range chains {
				block, err := c.BlockNumber(ctx, other.chainType)
				if other.name == down.name {
					assert.ErrorContains(t, err, down.name+" not connected")
					continue
				}
				require.NoError(t, err, other.name)
				assert.Equal(t, big.NewInt(7), block)
			}

			logs := make(chan types.Log)
			require.NoError(t, c.Subscribe(ctx, WithAddress(testAddress), WithChannel(logs), WithChainType(down.chainType)))

			endpoints[i].down.Store(false)
			require.Eventually(t, func() bool {
				expireRedialInterval(c, down.chainType)
				select {
				case l := <-logs:
					return l.BlockNumber == 8
				default:
					return false
				}
			}, 5*time.Second, 10*time.Millisecond)
			block, err := c.BlockNumber(ctx, down.chainType)
			require.NoError(t, err)
			assert.Equal(t, big.NewInt(7), block)
		})
	}
}

// Every endpoint hanging: New still returns, and closes what it had dialed.
func TestNewWithHangingEndpoints(t *testing.T) {
	for name, hang := range map[string]func(*endpoint){
		"handshake": func(e *endpoint) { e.hangHandshake = true },
		"chain id":  func(e *endpoint) { e.mute = true },
	} {
		t.Run(name, func(t *testing.T) {
			previous := dialTimeout
			dialTimeout = 200 * time.Millisecond
			t.Cleanup(func() { dialTimeout = previous })

			c, endpoints := newReader(t, func(_ string, e *endpoint) { hang(e) })
			assert.Equal(t, expectedChainTypes(), c.ChainIdToChainType)
			for i, chain := range chains {
				_, err := c.BlockNumber(context.Background(), chain.chainType)
				assert.ErrorContains(t, err, chain.name+" not connected")
				assert.Eventually(t, func() bool { return endpoints[i].open.Load() == 0 },
					5*time.Second, 10*time.Millisecond, "%s connection leaked", chain.name)
			}
		})
	}
}

// No handshake is answered until all chains are being dialed, so dialing them
// one after another would time out.
func TestNewDialsConcurrently(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(len(chains))
	all := make(chan struct{})
	go func() { wg.Wait(); close(all) }()
	gate := func() {
		wg.Done()
		select {
		case <-all:
		case <-time.After(5 * time.Second):
		}
	}

	previous := dialTimeout
	dialTimeout = 4 * time.Second
	t.Cleanup(func() { dialTimeout = previous })

	c, _ := newReader(t, func(_ string, e *endpoint) { e.gate = gate })
	for _, chain := range chains {
		_, err := c.BlockNumber(context.Background(), chain.chainType)
		assert.NoError(t, err, chain.name)
	}
}

// A reachable endpoint is registered under the id it reports (testnets
// included); one that was down at boot must turn out to be mainnet.
func TestRequiredChainId(t *testing.T) {
	const sepolia = "0xaa36a7"
	c, _ := newReader(t, func(chain string, e *endpoint) {
		if chain == "ethereum" {
			e.chainId = sepolia
		}
	})
	assert.Equal(t, Ethereum, c.ChainIdToChainType["11155111"])
	assert.NotContains(t, c.ChainIdToChainType, ethereumChainId)

	c, endpoints := newReader(t, func(chain string, e *endpoint) {
		if chain == "ethereum" {
			e.chainId = sepolia
			e.down.Store(true)
		}
	})
	endpoints[0].down.Store(false)
	expireRedialInterval(c, Ethereum)
	_, err := c.BlockNumber(context.Background(), Ethereum)
	assert.ErrorContains(t, err, "unexpected chain id 11155111, want 1")
	assert.Eventually(t, func() bool { return endpoints[0].open.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
}
