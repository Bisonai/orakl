package aerodrome

import (
	"context"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	kaia "github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	kaiacommon "github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bisonai.com/orakl/node/pkg/chain/utils"
	"bisonai.com/orakl/node/pkg/chain/websocketchainreader"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/uniswap"
)

const (
	// XSGD/USDC Slipstream pool on Base (token0 XSGD, token1 USDC, both 6
	// decimals) and its real slot0() response: 6 words, price 0.77114.
	pool     = "0x08537fb017485dab8bdd9af3fb7d9cd56e98cb61"
	slot0Hex = "0x0000000000000000000000000000000000000000e0ce29a7219cd76cf32087d2" +
		"fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff5d9" +
		"0000000000000000000000000000000000000000000000000000000000000378" +
		"0000000000000000000000000000000000000000000000000000000000000384" +
		"0000000000000000000000000000000000000000000000000000000000000384" +
		"0000000000000000000000000000000000000000000000000000000000000001"
	slot0Price = 0.7711400342037235
)

type fakeSub struct{ errs chan error }

func (s *fakeSub) Err() <-chan error { return s.errs }
func (s *fakeSub) Unsubscribe()      {}

type fakeClient struct {
	utils.ClientInterface
	query chan kaia.FilterQuery
	logs  chan chan<- types.Log
}

func (c *fakeClient) CallContract(context.Context, kaia.CallMsg, *big.Int) ([]byte, error) {
	return kaiacommon.FromHex(slot0Hex), nil
}

func (c *fakeClient) BlockNumber(context.Context) (*big.Int, error) { return big.NewInt(1), nil }

func (c *fakeClient) SubscribeFilterLogs(_ context.Context, q kaia.FilterQuery, ch chan<- types.Log) (kaia.Subscription, error) {
	c.query <- q
	c.logs <- ch
	return &fakeSub{errs: make(chan error)}, nil
}

func feed(extra string) common.Feed {
	return common.Feed{ID: 7, Name: "aerodrome:XSGD-USDC", Definition: json.RawMessage(
		`{"type": "AerodromePool", "chainId": "8453", "address": "` + pool + `", "token0Decimals": 6, "token1Decimals": 6` + extra + `}`)}
}

func options(client utils.ClientInterface, buffer chan *common.FeedData, f common.Feed) []common.DexFetcherOption {
	return []common.DexFetcherOption{
		common.WithFeeds([]common.Feed{f}),
		common.WithDexFeedDataBuffer(buffer),
		common.WithWebsocketChainReader(&websocketchainreader.ChainReader{
			BaseClient:         client,
			ChainIdToChainType: map[string]websocketchainreader.BlockchainType{"8453": websocketchainreader.Base},
			RetryPeriod:        time.Hour,
		}),
	}
}

func next(t *testing.T, buffer chan *common.FeedData) *common.FeedData {
	t.Helper()
	select {
	case fd := <-buffer:
		return fd
	case <-time.After(5 * time.Second):
		t.Fatal("no feed data")
		return nil
	}
}

func word(v *big.Int) []byte { return kaiacommon.LeftPadBytes(v.Bytes(), 32) }

// The config type "AerodromePool" must map to this provider's factory key.
func TestFeedType(t *testing.T) {
	assert.Equal(t, "AerodromePool", common.DexFeedType("aerodrome"))
}

func TestRunEmitsSlot0ThenSwapPrice(t *testing.T) {
	client := &fakeClient{query: make(chan kaia.FilterQuery, 1), logs: make(chan chan<- types.Log, 1)}
	buffer := make(chan *common.FeedData, 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go New(options(client, buffer, feed(""))...).Run(ctx)

	initial := next(t, buffer)
	assert.Equal(t, int32(7), initial.FeedID)
	assert.InDelta(t, slot0Price, initial.Value, 1e-12)

	q := <-client.query
	assert.Equal(t, []kaiacommon.Address{kaiacommon.HexToAddress(pool)}, q.Addresses)
	// keccak256("Swap(address,address,int256,int256,uint160,uint128,int24)")
	assert.Equal(t, [][]kaiacommon.Hash{{kaiacommon.HexToHash("0xc42079f94a6350d7e6235f29174924f928cc2ac818eb64fed8004e115fbcca67")}}, q.Topics)

	logs := <-client.logs
	logs <- types.Log{Data: []byte{1}} // undecodable: skipped, must not stop the loop
	var data []byte
	for _, v := range []*big.Int{big.NewInt(1), big.NewInt(1), new(big.Int).Lsh(big.NewInt(1), 96), big.NewInt(1), big.NewInt(0)} {
		data = append(data, word(v)...)
	}
	logs <- types.Log{Data: data}
	assert.InDelta(t, 1.0, next(t, buffer).Value, 1e-12)
}

// Why this provider exists: the uniswap provider cannot decode Slipstream.
func TestUniswapProviderCannotReadSlipstream(t *testing.T) {
	raw := (&fakeClient{})
	_, err := utils.ReadContract(context.Background(), raw, uniswap.SLOT0, pool)
	assert.Error(t, err)
	_, err = utils.ReadContract(context.Background(), raw, SLOT0, pool)
	assert.NoError(t, err)
}

func TestMissingChain(t *testing.T) {
	f := New(options(&fakeClient{}, nil, feed(""))...).(*AerodromeFetcher)
	_, err := f.getPriceThroughSlotCall(context.Background(), &common.DexFeedDefinition{ChainId: "10", Address: pool})
	assert.ErrorIs(t, err, errorSentinel.ErrFetcherNoMatchingChainID)
}

func TestGetTokenPrice(t *testing.T) {
	q96 := new(big.Int).Lsh(big.NewInt(1), 96)
	yes := true
	for name, tc := range map[string]struct {
		sqrt *big.Int
		def  common.DexFeedDefinition
		want float64
	}{
		"equal decimals":      {new(big.Int).Mul(q96, big.NewInt(2)), common.DexFeedDefinition{Token0Decimals: 6, Token1Decimals: 6}, 4},
		"reciprocal":          {new(big.Int).Mul(q96, big.NewInt(2)), common.DexFeedDefinition{Token0Decimals: 6, Token1Decimals: 6, Reciprocal: &yes}, 0.25},
		"token0 more decimal": {q96, common.DexFeedDefinition{Token0Decimals: 18, Token1Decimals: 6}, 1e12},
		"token1 more decimal": {q96, common.DexFeedDefinition{Token0Decimals: 6, Token1Decimals: 18}, 1e-12},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := getTokenPrice(tc.sqrt, &tc.def)
			require.NoError(t, err)
			assert.InEpsilon(t, tc.want, *got, 1e-12)
		})
	}
	for _, bad := range []*big.Int{nil, big.NewInt(0)} {
		_, err := getTokenPrice(bad, &common.DexFeedDefinition{})
		assert.ErrorIs(t, err, errorSentinel.ErrFetcherInvalidInput)
	}
}
