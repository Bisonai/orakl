package capybara

import (
	"context"
	"math/big"
	"testing"

	"github.com/kaiachain/kaia/blockchain/types"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/internal/dextest"
)

func TestLifecycle(t *testing.T) {
	token0, token1, amount := big.NewInt(1), big.NewInt(2), big.NewInt(1_000_000)
	dextest.Test(t, dextest.Provider{
		Definition: `{"chainId": "8453", "address": "0x1", "token0Decimals": 6, "token1Decimals": 6,
			"token0Address": "0x0000000000000000000000000000000000000001",
			"token1Address": "0x0000000000000000000000000000000000000002"}`,
		// from_token, to_token, from_amount, to_amount, to_token_fee
		SwapLog: types.Log{Data: dextest.Words(token0, token1, amount, amount, big.NewInt(0))},
		New: func(opts ...common.DexFetcherOption) (func(context.Context, common.Feed), func(context.Context, common.Feed) error) {
			f := New(opts...).(*CapybaraFetcher)
			return f.run, f.subscribeEvent
		},
	})
}
