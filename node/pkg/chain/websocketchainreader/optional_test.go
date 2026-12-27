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
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

type blockClient struct{ stubClient }

func (c *blockClient) BlockNumber(context.Context) (*big.Int, error) { return big.NewInt(7), nil }

type dialResult struct {
	client utils.ClientInterface
	err    error
}

// dialer returns the given results in order and counts dials.
func dialer(n *int, results ...dialResult) dialFunc {
	return func(context.Context) (utils.ClientInterface, error) {
		r := results[*n]
		*n++
		return r.client, r.err
	}
}

func connectAll(dial dialFunc) utils.ClientInterface { return connectChain("base", dial, dial) }

// allowRedial moves the last dial out of the redial interval.
func allowRedial(c utils.ClientInterface) {
	c.(*redialClient).lastDial = time.Now().Add(-redialInterval)
}

func TestConnectChainReachable(t *testing.T) {
	n, want := 0, &blockClient{}
	assert.Same(t, want, connectAll(dialer(&n, dialResult{want, nil})))
}

func TestConnectChainRecovers(t *testing.T) {
	ctx := context.Background()
	n, connected, down := 0, &blockClient{}, errors.New("down")
	c := connectAll(dialer(&n, dialResult{err: down}, dialResult{err: down}, dialResult{connected, nil}))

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
	assert.ErrorIs(t, err, errClientClosed)
}

func TestRedialClosedNeverDials(t *testing.T) {
	n := 0
	c := connectAll(dialer(&n, dialResult{err: errors.New("down")}))
	allowRedial(c)
	c.Close()
	_, err := c.BlockNumber(context.Background())
	assert.ErrorIs(t, err, errClientClosed)
	assert.Equal(t, 1, n)
}

// A stalled dial must block neither Close (a fetcher refresh closes the old
// reader while all feeds are stopped) nor the chain's other feeds, and its
// late connection must not leak.
func TestRedialStalledDial(t *testing.T) {
	started, release, late := make(chan struct{}), make(chan struct{}), &blockClient{}
	first := true
	c := connectAll(func(context.Context) (utils.ClientInterface, error) {
		if first {
			first = false
			return nil, errors.New("down")
		}
		close(started)
		<-release // ignores ctx, as the websocket handshake does
		return late, nil
	})
	allowRedial(c)
	dialErr := make(chan error, 1)
	go func() {
		_, err := c.BlockNumber(context.Background())
		dialErr <- err
	}()
	<-started

	done := make(chan struct{})
	go func() {
		_, err := c.BlockNumber(context.Background())
		assert.ErrorContains(t, err, "base not connected")
		c.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked by a stalled dial")
	}

	close(release)
	assert.ErrorIs(t, <-dialErr, errClientClosed)
	assert.True(t, late.closed)
}

func TestDialEthHidesUrl(t *testing.T) {
	for _, u := range []string{"wss://host/secret-key\x7f", "http://127.0.0.1:1/secret-key", "host/secret-key", "ws://127.0.0.1:1/secret-key"} {
		_, err := dialEth(u, baseChainId)(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret-key")
	}
}

func TestDialEthChecksChainId(t *testing.T) {
	_, err := dialEth(rpcServer(t, "0x1"), baseChainId)(context.Background())
	assert.ErrorContains(t, err, "unexpected chain id 1, want 8453")

	c, err := dialEth(rpcServer(t, "0x2105"), baseChainId)(context.Background())
	require.NoError(t, err)
	c.Close()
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
	assert.NotContains(t, c.ChainIdToChainType, baseChainId)
	c.Close()

	// an unset required URL still fails New
	_, err = New(append(required, WithPolygonWebsocketUrl(""))...)
	assert.ErrorIs(t, err, errorSentinel.ErrChainWebsocketUrlNotProvided)
}
