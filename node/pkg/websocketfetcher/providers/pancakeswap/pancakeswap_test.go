package pancakeswap

import (
	"context"
	"math/big"
	"testing"

	"github.com/kaiachain/kaia/blockchain/types"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/internal/dextest"
)

func TestLifecycle(t *testing.T) {
	zero, q96 := big.NewInt(0), new(big.Int).Lsh(big.NewInt(1), 96)
	dextest.Test(t, dextest.Provider{
		Definition: `{"chainId": "8453", "address": "0x1", "token0Decimals": 6, "token1Decimals": 6}`,
		SwapLog:    types.Log{Data: dextest.Words(zero, zero, q96, zero, zero, zero, zero)},
		New: func(opts ...common.DexFetcherOption) (func(context.Context, common.Feed), func(context.Context, common.Feed) error) {
			f := New(opts...).(*PancakeswapFetcher)
			return f.run, f.subscribeEvent
		},
	})
}
