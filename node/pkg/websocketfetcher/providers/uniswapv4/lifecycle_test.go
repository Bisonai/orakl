package uniswapv4

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"github.com/kaiachain/kaia/blockchain/types"
	kaiacommon "github.com/kaiachain/kaia/common"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/internal/dextest"
)

func TestLifecycle(t *testing.T) {
	poolID := "0x" + strings.Repeat("ab", 32)
	zero, q96 := big.NewInt(0), new(big.Int).Lsh(big.NewInt(1), 96)
	dextest.Test(t, dextest.Provider{
		Definition: `{"chainId": "8453", "poolId": "` + poolID + `", "token0Decimals": 6, "token1Decimals": 6}`,
		SwapLog: types.Log{
			Topics: []kaiacommon.Hash{SwapEventTopic0(), kaiacommon.HexToHash(poolID)},
			Data:   dextest.Words(zero, zero, q96, zero, zero, zero),
		},
		New: func(opts ...common.DexFetcherOption) (func(context.Context, common.Feed), func(context.Context, common.Feed) error) {
			f := New(opts...).(*V4Fetcher)
			return f.run, f.subscribeEvent
		},
	})
}
