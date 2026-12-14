package websocketchainreader

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

type blockClient struct{ stubClient }

func (c *blockClient) BlockNumber(context.Context) (*big.Int, error) { return big.NewInt(7), nil }

type dialResult struct {
	client  utils.ClientInterface
	chainId string
	err     error
}

// dialer returns the given results in order and counts dials.
func dialer(n *int, results ...dialResult) dialFunc {
	return func(context.Context) (utils.ClientInterface, string, error) {
		r := results[*n]
		*n++
		return r.client, r.chainId, r.err
	}
}

// allowRedial moves the last dial out of the redial interval.
func allowRedial(c utils.ClientInterface) {
	c.(*redialClient).lastDial = time.Now().Add(-optionalRedialInterval)
}

func TestConnectOptionalReachable(t *testing.T) {
	n, want := 0, &blockClient{}
	// a testnet keeps its own chain id
	c, chainId := connectOptional("base", baseMainnetChainId, dialer(&n, dialResult{want, "84532", nil}))
	assert.Same(t, want, c)
	assert.Equal(t, "84532", chainId)
}

func TestConnectOptionalRecovers(t *testing.T) {
	ctx := context.Background()
	n, connected, down := 0, &blockClient{}, errors.New("down")
	c, chainId := connectOptional("base", baseMainnetChainId, dialer(&n,
		dialResult{err: down}, dialResult{err: down}, dialResult{connected, baseMainnetChainId, nil}))
	require.Equal(t, baseMainnetChainId, chainId, "chain must stay known, else feeds give up for good")

	_, err := c.BlockNumber(ctx)
	assert.ErrorIs(t, err, down)
	assert.Equal(t, 1, n, "no redial within the interval")

	allowRedial(c)
	_, err = c.BlockNumber(ctx)
	assert.ErrorIs(t, err, down)
	assert.Equal(t, 2, n)

	allowRedial(c)
	for i := 0; i < 2; i++ {
		got, err := c.BlockNumber(ctx)
		require.NoError(t, err)
		assert.Equal(t, big.NewInt(7), got)
	}
	assert.Equal(t, 3, n, "connected client is reused")

	c.Close()
	assert.True(t, connected.closed)
	_, err = c.BlockNumber(ctx)
	assert.ErrorIs(t, err, errOptionalClientClosed)
}

func TestRedialRejectsWrongChain(t *testing.T) {
	n, wrong := 0, &blockClient{}
	c, _ := connectOptional("base", baseMainnetChainId, dialer(&n,
		dialResult{err: errors.New("down")}, dialResult{wrong, "1", nil}))
	allowRedial(c)
	_, err := c.BlockNumber(context.Background())
	assert.ErrorContains(t, err, "unexpected chain id 1")
	assert.True(t, wrong.closed)
}

func TestRedialClosedNeverDials(t *testing.T) {
	n := 0
	c, _ := connectOptional("base", baseMainnetChainId, dialer(&n, dialResult{err: errors.New("down")}))
	allowRedial(c)
	c.Close()
	_, err := c.BlockNumber(context.Background())
	assert.ErrorIs(t, err, errOptionalClientClosed)
	assert.Equal(t, 1, n)
}

func TestDialEthHidesUrl(t *testing.T) {
	_, _, err := dialEth("wss://host/secret-key\x7f")(context.Background())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret-key")
}

// rpcServer answers eth_chainId with chainId over a websocket.
func rpcServer(t *testing.T, chainId string) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			var req struct {
				ID any `json:"id"`
			}
			if wsjson.Read(r.Context(), conn, &req) != nil {
				return
			}
			if wsjson.Write(r.Context(), conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": chainId}) != nil {
				return
			}
		}
	}))
	t.Cleanup(s.Close)
	return "ws" + strings.TrimPrefix(s.URL, "http")
}

// Dead Base and Arbitrum endpoints must not stop the other chains.
func TestNewSurvivesUnreachableOptionalChains(t *testing.T) {
	const dead = "ws://127.0.0.1:1"
	required := []ChainReaderOption{
		WithEthWebsocketUrl(rpcServer(t, "0x1")),
		WithKaiaWebsocketUrl(rpcServer(t, "0x2019")),
		WithBSCWebsocketUrl(rpcServer(t, "0x38")),
		WithPolygonWebsocketUrl(rpcServer(t, "0x89")),
	}

	c, err := New(append(required, WithBaseWebsocketUrl(dead), WithArbitrumWebsocketUrl(dead))...)
	require.NoError(t, err)
	assert.Equal(t, map[string]BlockchainType{"1": Ethereum, "8217": Kaia, "56": BSC, "137": Polygon, "8453": Base, "42161": Arbitrum}, c.ChainIdToChainType)
	_, err = c.BlockNumber(context.Background(), Base)
	assert.ErrorContains(t, err, "base not connected")
	c.Close()

	// unset: not registered, as before
	c, err = New(required...)
	require.NoError(t, err)
	assert.NotContains(t, c.ChainIdToChainType, baseMainnetChainId)
	c.Close()

	// a required chain still fails New
	_, err = New(append(required, WithPolygonWebsocketUrl(dead))...)
	assert.Error(t, err)
}
