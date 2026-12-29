package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"bisonai.com/orakl/node/pkg/metrics/submission"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/crypto"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logsClient puts logs, and status if set, in the receipts of mined txs. Like
// a real client it returns nothing once ctx is done.
type logsClient struct {
	*chainFakeClient
	logs   []*types.Log
	failed bool
}

func (c *logsClient) TransactionReceipt(ctx context.Context, h common.Hash) (*types.Receipt, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	r, err := c.chainFakeClient.TransactionReceipt(ctx, h)
	if err != nil {
		return nil, err
	}
	r.Logs = c.logs
	if c.failed {
		r.Status = types.ReceiptStatusFailed
	}
	return r, nil
}

// updated returns the logs of n accepted prices, each from its own feed.
func updated(n int) []*types.Log {
	var logs []*types.Log
	for i := range n {
		logs = append(logs, &types.Log{
			Address: common.BigToAddress(big.NewInt(int64(1000 + i))),
			Topics:  []common.Hash{utils.FeedUpdatedTopic, common.BigToHash(big.NewInt(int64(i)))},
			Data:    []byte{},
			Index:   uint(i),
		})
	}
	return logs
}

func priceCounts(t *testing.T) (accepted, skipped float64) {
	t.Helper()
	get := func(result string) float64 {
		return counterValue(t, metricnames.ReporterPrices, map[string]string{metricnames.ResultLabel: result})
	}
	return get(submission.PriceAccepted), get(submission.PriceSkipped)
}

func TestSubmitCountsSkippedPrices(t *testing.T) {
	unrelated := []*types.Log{
		{Topics: []common.Hash{crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)")), {1}}},
		{Topics: nil},
	}
	mineAll := func(c *chainFakeClient, tx *types.Transaction) { c.mine(tx.Hash()) }
	mineReplacement := func(c *chainFakeClient, tx *types.Transaction) {
		if tx.GasPrice().Cmp(g(200)) > 0 {
			c.mine(tx.Hash())
		}
	}

	for _, tc := range []struct {
		name              string
		purpose           string
		total             int // 0: none attached
		logs              []*types.Log
		failed            bool
		onSend            func(c *chainFakeClient, tx *types.Transaction)
		mineWait          time.Duration
		market            *feeHistory
		err               error
		accepted, skipped float64
		txs, receipts     int // receipts 0: not checked
	}{
		{name: "all accepted", total: 50, logs: updated(50), accepted: 50, receipts: 1},
		{name: "some skipped", total: 50, logs: updated(33), accepted: 33, skipped: 17, receipts: 1},
		{name: "all skipped", total: 50, skipped: 50, receipts: 1},
		{name: "unrelated logs", total: 3, logs: append(updated(2), unrelated...), accepted: 2, skipped: 1, receipts: 1},
		{name: "replaced", total: 50, logs: updated(49), onSend: mineReplacement, market: outbidMarket, accepted: 49, skipped: 1, txs: 2},
		// the wait is over at once, so only the lookup after it sees the receipt
		{name: "timed out, then mined", total: 50, logs: updated(20), mineWait: time.Nanosecond, accepted: 20, skipped: 30, receipts: 1},
		{name: "timed out, then reverted", total: 50, failed: true, mineWait: time.Nanosecond, err: errorSentinel.ErrChainTransactionFail},
		{name: "reverted", total: 50, failed: true, err: errorSentinel.ErrChainTransactionFail},
		{name: "not mined", total: 50, onSend: func(*chainFakeClient, *types.Transaction) {}, mineWait: 50 * time.Millisecond, err: errorSentinel.ErrChainMineTimeout},
		{name: "rotation", purpose: submission.PurposeRotate, logs: updated(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			market := tc.market
			if market == nil {
				market = history(25, block{25, 0.01, 27.5})
			}
			h, base := newReplaceTest(t, g(27.5), market)
			c := &logsClient{chainFakeClient: base, logs: tc.logs, failed: tc.failed}
			h.client = c
			base.onSend = mineAll
			if tc.onSend != nil {
				base.onSend = tc.onSend
			}
			if tc.mineWait > 0 {
				h.mineWait = tc.mineWait
			}
			ctx, purpose := context.Background(), submission.PurposeSubmit
			if tc.total > 0 {
				ctx = WithPriceCount(ctx, tc.total)
			}
			if tc.purpose != "" {
				purpose = tc.purpose
			}
			accepted, skipped := priceCounts(t)

			require.ErrorIs(t, h.submitDelegatedFallbackDirect(ctx, purpose, "0x1234", testSubmitFunc, big.NewInt(1)), tc.err)

			acceptedAfter, skippedAfter := priceCounts(t)
			assert.Equal(t, tc.accepted, acceptedAfter-accepted, "accepted")
			assert.Equal(t, tc.skipped, skippedAfter-skipped, "skipped")
			assert.Len(t, base.sent(), max(tc.txs, 1))
			if tc.receipts > 0 {
				assert.Equal(t, tc.receipts, base.receipts, "receipt lookups")
			}
		})
	}
}

// Only many skipped prices in one tx are worth a line.
func TestSkippedPricesLogged(t *testing.T) {
	logger := log.Logger
	defer func() { log.Logger = logger }()

	for _, tc := range []struct {
		accepted int
		want     bool
	}{{50, false}, {49, false}, {41, false}, {40, true}, {0, true}} {
		var out bytes.Buffer
		log.Logger = zerolog.New(&out)
		ctx := WithOldestPrice(WithPriceCount(context.Background(), 50), time.Now().Add(-time.Minute))
		recordPrices(ctx, &types.Receipt{Logs: updated(tc.accepted)})
		if !tc.want {
			assert.Empty(t, out.String(), "accepted %d", tc.accepted)
			continue
		}
		assert.Equal(t, 1, bytes.Count(out.Bytes(), []byte("\n")))
		assert.Contains(t, out.String(), `"level":"warn"`)
		assert.Contains(t, out.String(), `"total":50`)
		assert.Contains(t, out.String(), `"oldestPriceAgeMs":6`)
	}
}

// A receipt as a Kaia node returns it (kairos, 1 price, accepted; signatures
// and other fields the client drops are cut).
const kairosReceipt = `{"blockNumber":"0xe1e38eb","contractAddress":null,"gasUsed":"0x1ecb8","logs":[{"address":"0x38bcd983577326b63829be8fffc4abc3842d5d61","topics":["0x3f09988faddccf7d8e3cb3ee6a00b082a80f963088476c31b034d6fe8fb75fb5","0x000000000000000000000000000000000000000000000000000000000010bda2"],"data":"0x","blockNumber":"0xe1e38eb","transactionHash":"0x7aec7b02b60907bf67144ca7b298d61cf9bc011bed4efe2d4f6dd6b77a248d3a","transactionIndex":"0x0","blockHash":"0x0a34ca095173bf1bf2d0a14b648d1434cc935b74d8ca9dcbcbfd2a0eafe1c47e","logIndex":"0x0","removed":false}],"logsBloom":"0x00000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000080000000000000000000000000000000000001000000000000000000000000000000000000000000000000000000000000000000000000000000000000010000000200000000000000000002000000000020000000000000000000000000000200000000000000000000000000000000200000000000000000000000000000000000000000000000000000","status":"0x1","transactionHash":"0x7aec7b02b60907bf67144ca7b298d61cf9bc011bed4efe2d4f6dd6b77a248d3a","type":"TxTypeFeeDelegatedSmartContractExecution"}`

func TestRecordPricesRealReceipt(t *testing.T) {
	var receipt types.Receipt
	require.NoError(t, json.Unmarshal([]byte(kairosReceipt), &receipt))
	submission.Register()
	accepted, skipped := priceCounts(t)

	recordPrices(WithPriceCount(context.Background(), 1), &receipt)

	acceptedAfter, skippedAfter := priceCounts(t)
	assert.Equal(t, accepted+1, acceptedAfter)
	assert.Equal(t, skipped, skippedAfter)
}
