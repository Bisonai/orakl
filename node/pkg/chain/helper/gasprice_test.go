package helper

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"bisonai.com/orakl/node/pkg/metrics/submission"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/common/hexutil"
	"github.com/kaiachain/kaia/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func g(x float64) *big.Int { // gkei
	v, _ := new(big.Float).Mul(big.NewFloat(x), new(big.Float).SetInt(gkei)).Int(nil)
	return v
}

func hb(x *big.Int) *hexutil.Big { return (*hexutil.Big)(x) }

// block is one block of a fake fee history: base fee, fullness, median price.
type block struct{ base, ratio, median float64 }

func history(next float64, blocks ...block) *feeHistory {
	h := &feeHistory{OldestBlock: hb(big.NewInt(1))}
	for _, b := range blocks {
		h.BaseFee = append(h.BaseFee, hb(g(b.base)))
		h.GasUsedRatio = append(h.GasUsedRatio, b.ratio)
		h.Reward = append(h.Reward, []*hexutil.Big{hb(g(b.median - b.base))})
	}
	h.BaseFee = append(h.BaseFee, hb(g(next)))
	return h
}

// fakePrices is a priceSource counting its calls.
type fakePrices struct {
	mu         sync.Mutex
	delay      time.Duration
	history    *feeHistory
	historyErr error
	lowerErr   error
	fees       int
	lowers     int
}

func (f *fakePrices) FeeHistory(ctx context.Context, _ int, _ []float64) (*feeHistory, error) {
	time.Sleep(f.delay)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fees++
	return f.history, f.historyErr
}

func (f *fakePrices) LowerBoundGasPrice(ctx context.Context) (*big.Int, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lowers++
	if f.lowerErr != nil {
		return nil, f.lowerErr
	}
	return g(25), nil
}

func (f *fakePrices) calls() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fees, f.lowers
}

func newTestPricer(src *fakePrices, capGkei float64) *gasPricer {
	return &gasPricer{source: src, cap: g(capGkei), now: time.Now}
}

func TestMarketFrom(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    *feeHistory
		want *big.Int // nil: calm
	}{
		{"calm, one overpaying tx", history(25, block{25, 0.003, 41.2}, block{25, 0, 25}, block{25, 0.01, 27.5}), nil},
		{"full block", history(25, block{25, 0.2, 27.5}, block{25, 0.96, 200}, block{25, 0.3, 45.6}), g(200)},
		{"base fee rising, light blocks: no median", history(26.2, block{25, 0.1, 30}, block{25, 0.2, 139}, block{25, 0.4, 165}), nil},
		{"own batch in light block after a burst", history(90, block{95, 0.13, 228.8}, block{92, 0.14, 228.8}, block{90, 0.2, 228.8}), nil},
		{"light blocks ignored", history(30, block{29, 0, 29}, block{29.5, 0.9, 140}, block{30, 0.3, 300}), g(140)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := marketFrom(tc.h)
			require.NoError(t, err)
			assert.Equal(t, tc.want, m.price)
			assert.Equal(t, (*big.Int)(tc.h.BaseFee[len(tc.h.BaseFee)-1]), m.nextBaseFee)
		})
	}

	_, err := marketFrom(&feeHistory{GasUsedRatio: []float64{1}})
	assert.ErrorIs(t, err, errBadFeeHistory)
}

func TestInitialPrice(t *testing.T) {
	ctx := context.Background()
	busy := history(30, block{28, 1, 200}, block{29, 1, 208}, block{30, 0.9, 165})

	t.Run("calm: suggestion, no fee history", func(t *testing.T) {
		src := &fakePrices{history: busy}
		p := newTestPricer(src, 250)
		for range 3 {
			assert.Equal(t, g(27.5), p.initialPrice(ctx, g(27.5)))
		}
		fees, lowers := src.calls()
		assert.Equal(t, 0, fees)
		assert.Equal(t, 1, lowers, "lower bound read once")
	})
	t.Run("busy: market price", func(t *testing.T) {
		p := newTestPricer(&fakePrices{history: busy}, 250)
		assert.Equal(t, g(208), p.initialPrice(ctx, g(60)))
	})
	t.Run("busy: capped", func(t *testing.T) {
		p := newTestPricer(&fakePrices{history: busy}, 150)
		assert.Equal(t, g(150), p.initialPrice(ctx, g(60)))
	})
	t.Run("never below suggestion", func(t *testing.T) {
		p := newTestPricer(&fakePrices{history: busy}, 150)
		assert.Equal(t, g(300), p.initialPrice(ctx, g(300)))
	})
	t.Run("fee history fails: suggestion", func(t *testing.T) {
		p := newTestPricer(&fakePrices{historyErr: errFakeRPC}, 250)
		assert.Equal(t, g(60), p.initialPrice(ctx, g(60)))
	})
	t.Run("lower bound fails: default, asked again later", func(t *testing.T) {
		src := &fakePrices{history: busy, lowerErr: errFakeRPC}
		p := newTestPricer(src, 250)
		now := time.Now()
		p.now = func() time.Time { return now }
		for range 3 {
			assert.Equal(t, g(27.5), p.initialPrice(ctx, g(27.5)))
		}
		_, lowers := src.calls()
		assert.Equal(t, 1, lowers, "no lookup per send")

		now = now.Add(lowerBoundRetry + time.Second)
		src.lowerErr = nil
		assert.Equal(t, g(27.5), p.initialPrice(ctx, g(27.5)))
		_, lowers = src.calls()
		assert.Equal(t, 2, lowers)
		assert.Equal(t, g(25), p.lowerBound)
	})
	t.Run("no price source", func(t *testing.T) {
		assert.Equal(t, g(60), (&gasPricer{}).initialPrice(ctx, g(60)))
		var nilPricer *gasPricer
		assert.Equal(t, g(60), nilPricer.initialPrice(ctx, g(60)))
	})
}

func TestReplacementPrice(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		h       *feeHistory
		cap     float64
		current float64
		want    *big.Int // nil: keep waiting
	}{
		{"calm", history(25, block{25, 0.01, 41.2}, block{25, 0, 25}, block{25, 0.02, 27.5}), 250, 27.5, nil},
		{"outbid", history(29, block{28, 1, 200}, block{29, 1, 208}, block{29, 0.9, 165}), 250, 27.5, mulPercent(g(208), 110)},
		{"not outbid", history(29, block{28, 1, 200}, block{29, 1, 208}, block{29, 0.9, 165}), 250, 228.8, nil},
		{"capped", history(29, block{28, 1, 200}, block{29, 1, 208}, block{29, 0.9, 165}), 150, 27.5, g(150)},
		{"already at cap", history(29, block{28, 1, 200}, block{29, 1, 208}, block{29, 0.9, 165}), 150, 150, nil},
		{"below next base fee", history(60, block{50, 0.2, 55}, block{55, 0.1, 58}, block{58, 0.1, 59}), 250, 55, g(66)},
		{"after a burst, own batches in light blocks", history(90, block{95, 0.13, 228.8}, block{92, 0.14, 228.8}, block{90, 0.2, 228.8}), 250, 228.8, nil},
		{"after a burst, below base fee", history(90, block{95, 0.13, 228.8}, block{92, 0.14, 228.8}, block{90, 0.2, 228.8}), 250, 27.5, g(99)},
		{"cap allows less than 10 % more", history(29, block{28, 1, 104}, block{29, 1, 104}, block{29, 1, 104}), 105, 100, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPricer(&fakePrices{history: tc.h}, tc.cap)
			p.calmPrice(ctx) // lower bound known, as after the first send
			assert.Equal(t, tc.want, p.replacementPrice(ctx, g(tc.current)))
		})
	}
}

// Without the lower bound, a calm block with one overpaying tx is still calm.
func TestReplacementPriceLowerBoundUnknown(t *testing.T) {
	src := &fakePrices{history: history(25, block{25, 0.003, 41.2}, block{25, 0, 25}, block{25, 0.01, 27.5}), lowerErr: errFakeRPC}
	p := newTestPricer(src, 250)
	p.calmPrice(context.Background())
	assert.Nil(t, p.replacementPrice(context.Background(), g(27.5)))
}

// A slow lookup is made once for concurrent callers, a failed one is not
// repeated by every caller.
func TestMarketShared(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  *fakePrices
	}{
		{"slow", &fakePrices{delay: 100 * time.Millisecond, history: history(30, block{29, 1, 200}, block{30, 1, 200}, block{30, 1, 200})}},
		{"failing", &fakePrices{delay: 100 * time.Millisecond, historyErr: errFakeRPC}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPricer(tc.src, 250)
			var wg sync.WaitGroup
			start := time.Now()
			for range 10 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = p.market(context.Background())
				}()
			}
			wg.Wait()
			fees, _ := tc.src.calls()
			assert.Equal(t, 1, fees)
			assert.Less(t, time.Since(start), 500*time.Millisecond, "callers wait for one lookup, not one each")
		})
	}
}

func TestMarketRetryAfterFailure(t *testing.T) {
	src := &fakePrices{historyErr: errFakeRPC}
	p := newTestPricer(src, 250)
	now := time.Now()
	p.now = func() time.Time { return now }

	_, err := p.market(context.Background())
	require.ErrorIs(t, err, errFakeRPC)
	_, err = p.market(context.Background())
	require.ErrorIs(t, err, errFakeRPC)
	fees, _ := src.calls()
	assert.Equal(t, 1, fees)

	now = now.Add(marketRetry + time.Second)
	src.historyErr, src.history = nil, outbidMarket
	m, err := p.market(context.Background())
	require.NoError(t, err)
	assert.Equal(t, g(208), m.price)
}

// An earlier version mined after the timeout is not a tx unmined too long.
func TestUnconfirmedTooLongSeesReplacedVersions(t *testing.T) {
	client := &slowFakeClient{next: 101}
	h, _ := newTimedOutTest(t, client)
	ctx, now := context.Background(), time.Now()
	v0, v1 := common.Hash{1}, common.Hash{2}

	require.False(t, h.unconfirmedTooLong(ctx, v1, now, v0))
	minedV0 := &hashReceiptClient{slowFakeClient: client, mined: v0}
	h.client = minedV0
	assert.False(t, h.unconfirmedTooLong(ctx, common.Hash{3}, now.Add(2*unconfirmedMax)))
}

// hashReceiptClient has a receipt for one hash only.
type hashReceiptClient struct {
	*slowFakeClient
	mined common.Hash
}

func (c *hashReceiptClient) TransactionReceipt(_ context.Context, h common.Hash) (*types.Receipt, error) {
	if h == c.mined {
		return &types.Receipt{Status: types.ReceiptStatusSuccessful}, nil
	}
	return nil, kaia.NotFound
}

func TestWithGasPrice(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	wallet := common.Bytes2Hex(crypto.FromECDSA(key))
	from := crypto.PubkeyToAddress(key.PublicKey)
	chainID := big.NewInt(1001)
	to := common.HexToAddress("0x1234")
	data := []byte{0xf0, 0x71, 0x54, 0xbe}

	fd, err := types.NewTransactionWithMap(types.TxTypeFeeDelegatedSmartContractExecution, map[types.TxValueKeyType]interface{}{
		types.TxValueKeyNonce: uint64(7), types.TxValueKeyGasPrice: g(27.5), types.TxValueKeyGasLimit: uint64(6_000_000),
		types.TxValueKeyTo: to, types.TxValueKeyAmount: big.NewInt(0), types.TxValueKeyFrom: from,
		types.TxValueKeyData: data, types.TxValueKeyFeePayer: common.Address{},
	})
	require.NoError(t, err)
	fd, err = types.SignTx(fd, types.NewEIP155Signer(chainID), key)
	require.NoError(t, err)
	legacy, err := types.SignTx(types.NewTransaction(7, to, big.NewInt(0), 6_000_000, g(27.5), data), types.NewEIP155Signer(chainID), key)
	require.NoError(t, err)

	for _, tx := range []*types.Transaction{fd, legacy} {
		t.Run(tx.Type().String(), func(t *testing.T) {
			got, err := utils.WithGasPrice(tx, g(200), wallet, chainID)
			require.NoError(t, err)
			assert.Equal(t, tx.Type(), got.Type())
			assert.Equal(t, g(200), got.GasPrice())
			assert.Equal(t, tx.Nonce(), got.Nonce())
			assert.Equal(t, tx.Gas(), got.Gas())
			assert.Equal(t, *tx.To(), *got.To())
			assert.Equal(t, tx.Data(), got.Data())
			assert.NotEqual(t, tx.Hash(), got.Hash())
			sender, err := types.Sender(types.NewEIP155Signer(chainID), got)
			require.NoError(t, err)
			assert.Equal(t, from, sender)
		})
	}
}

// chainFakeClient is a node with a tx pool: a sent tx is mined once
// mine(hash) is called; sendErr fails sends after the first.
type chainFakeClient struct {
	*nonceFakeClient
	*fakePrices
	suggested *big.Int

	mu       sync.Mutex
	attempts int
	txs      []*types.Transaction
	mined    map[common.Hash]bool
	sendErr  error
	// keepOnErr: a failed send still reaches the pool (ambiguous error)
	keepOnErr bool
	onSend    func(c *chainFakeClient, tx *types.Transaction)
	receipts  int
}

func (c *chainFakeClient) SuggestGasPrice(context.Context) (*big.Int, error) { return c.suggested, nil }
func (c *chainFakeClient) SendTransaction(_ context.Context, tx *types.Transaction) error {
	c.mu.Lock()
	c.attempts++
	if len(c.txs) > 0 && c.sendErr != nil {
		if c.keepOnErr {
			c.txs = append(c.txs, tx)
			c.mined[tx.Hash()] = true
		}
		c.mu.Unlock()
		return c.sendErr
	}
	c.txs = append(c.txs, tx)
	onSend := c.onSend
	c.mu.Unlock()
	if onSend != nil {
		onSend(c, tx)
	}
	return nil
}
func (c *chainFakeClient) TransactionReceipt(_ context.Context, h common.Hash) (*types.Receipt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.receipts++
	if c.mined[h] {
		return &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: h}, nil
	}
	return nil, kaia.NotFound
}
func (c *chainFakeClient) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return 100, nil
}
func (c *chainFakeClient) mine(h common.Hash) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mined[h] = true
}
func (c *chainFakeClient) sent() []*types.Transaction {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*types.Transaction(nil), c.txs...)
}

var outbidMarket = history(29, block{28, 1, 200}, block{29, 1, 208}, block{29, 0.9, 165})

func newReplaceTest(t *testing.T, suggested *big.Int, h *feeHistory) (*ChainHelper, *chainFakeClient) {
	t.Helper()
	submission.Register()
	base, _ := newNonceTestHelper(t)
	c := &chainFakeClient{fakePrices: &fakePrices{history: h}, suggested: suggested, mined: map[common.Hash]bool{}}
	base.client = c
	base.prices = &gasPricer{source: c, cap: g(250), now: time.Now}
	base.pollInterval = 10 * time.Millisecond
	base.mineWait = 2 * time.Second
	base.delegatorUrl = echoDelegator(t, nil)
	return base, c
}

// echoDelegator returns the url of a delegator that returns the tx it gets
// (no fee payer signature: the fake client doesn't check it). fail, if set,
// decides per call (1-based) whether to answer 500.
func echoDelegator(t *testing.T, fail func(call int32) bool) string {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail != nil && fail(calls.Add(1)) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var p struct {
			RawTx string `json:"rawTx"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		_ = json.NewEncoder(w).Encode(map[string]string{"signedRawTx": p.RawTx})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func replacementCount(t *testing.T) float64 {
	return counterValue(t, metricnames.ReporterReplacements, map[string]string{metricnames.PurposeLabel: submission.PurposeSubmit})
}

func submitTest(h *ChainHelper) error {
	return h.SubmitDelegatedFallbackDirect(context.Background(), "0x1234", testSubmitFunc, big.NewInt(1))
}

// A tx priced in the calm before a burst is outbid: the same nonce is sent
// again at the market price, and the replacement is mined.
func TestSubmitReplacesOutbidTx(t *testing.T) {
	h, c := newReplaceTest(t, g(27.5), outbidMarket)
	c.onSend = func(c *chainFakeClient, tx *types.Transaction) {
		if tx.GasPrice().Cmp(g(200)) > 0 {
			c.mine(tx.Hash())
		}
	}
	before := replacementCount(t)

	require.NoError(t, submitTest(h))

	sent := c.sent()
	require.Len(t, sent, 2)
	assert.Equal(t, g(27.5), sent[0].GasPrice())
	assert.Equal(t, mulPercent(g(208), 110), sent[1].GasPrice())
	assert.Equal(t, sent[0].Nonce(), sent[1].Nonce())
	assert.Equal(t, before+1, replacementCount(t))
	assert.Equal(t, uint64(101), h.noncemanager.Acquire().Nonce, "nonce pool kept")
}

// When busy at send time, the first tx is priced at the market already.
func TestSubmitPricesAtMarketWhenBusy(t *testing.T) {
	h, c := newReplaceTest(t, g(60), outbidMarket)
	c.onSend = func(c *chainFakeClient, tx *types.Transaction) { c.mine(tx.Hash()) }

	require.NoError(t, submitTest(h))

	sent := c.sent()
	require.Len(t, sent, 1)
	assert.Equal(t, g(208), sent[0].GasPrice())
}

// Calm: priced and sent as before, no fee history read.
func TestSubmitCalmAddsNoCalls(t *testing.T) {
	h, c := newReplaceTest(t, g(27.5), history(25, block{25, 0.01, 41.2}, block{25, 0, 25}, block{25, 0.01, 27.5}))
	c.onSend = func(c *chainFakeClient, tx *types.Transaction) { c.mine(tx.Hash()) }

	require.NoError(t, submitTest(h))

	require.Len(t, c.sent(), 1)
	fees, _ := c.calls()
	assert.Equal(t, 0, fees)
}

// The original is mined while the replacement is sent: "nonce too low" is
// not an error, the original's receipt is.
func TestSubmitOriginalMinedDuringReplacement(t *testing.T) {
	h, c := newReplaceTest(t, g(27.5), outbidMarket)
	c.sendErr = errors.New("nonce too low")
	c.onSend = func(c *chainFakeClient, tx *types.Transaction) {
		go func() {
			time.Sleep(50 * time.Millisecond)
			c.mine(tx.Hash())
		}()
	}

	require.NoError(t, submitTest(h))
	require.Len(t, c.sent(), 1)
}

// Neither version mined in time: the timeout refinement sees all of them.
func TestSubmitReplacedButNotMined(t *testing.T) {
	h, c := newReplaceTest(t, g(27.5), outbidMarket)
	h.mineWait = 300 * time.Millisecond

	err := submitTest(h)

	// pending nonce 100 = nonce of the tx: may be lost, the pool is reset
	require.ErrorIs(t, err, errorSentinel.ErrChainMineTimeout)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	sent := c.sent()
	require.Len(t, sent, 2, "one replacement: already above the market")

	// an earlier version mined just after the deadline counts
	c.mine(sent[0].Hash())
	assert.NoError(t, h.checkTimedOut(context.Background(), sent[1], err, sent[0].Hash()))
}

// With a delegator, the replacement is fee delegated again.
func TestSubmitReplacementIsFeeDelegated(t *testing.T) {
	var mu sync.Mutex
	var signedPrices []*big.Int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			RawTx string `json:"rawTx"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&p))
		tx, err := utils.HashToTx(p.RawTx)
		require.NoError(t, err)
		mu.Lock()
		signedPrices = append(signedPrices, tx.GasPrice())
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"signedRawTx": utils.TxToHash(tx)})
	}))
	defer server.Close()

	h, c := newReplaceTest(t, g(27.5), outbidMarket)
	h.delegatorUrl = server.URL
	c.onSend = func(c *chainFakeClient, tx *types.Transaction) {
		if tx.GasPrice().Cmp(g(200)) > 0 {
			c.mine(tx.Hash())
		}
	}

	require.NoError(t, submitTest(h))

	sent := c.sent()
	require.Len(t, sent, 2)
	for _, tx := range sent {
		assert.Equal(t, types.TxTypeFeeDelegatedSmartContractExecution, tx.Type())
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []*big.Int{g(27.5), mulPercent(g(208), 110)}, signedPrices)
}

// A replacement whose send returned an ambiguous error but was mined counts.
func TestSubmitReplacementSendErrorButMined(t *testing.T) {
	h, c := newReplaceTest(t, g(27.5), outbidMarket)
	c.sendErr, c.keepOnErr = context.DeadlineExceeded, true

	require.NoError(t, submitTest(h))
	require.Len(t, c.sent(), 2)
}

// A failed replacement send is not rebuilt and resent on every poll.
func TestSubmitFailedReplacementNotRetriedEveryPoll(t *testing.T) {
	h, c := newReplaceTest(t, g(27.5), outbidMarket)
	h.mineWait = 500 * time.Millisecond // 50 polls of 10 ms
	c.sendErr = errors.New("insufficient funds")

	require.Error(t, submitTest(h))
	c.mu.Lock()
	defer c.mu.Unlock()
	// first send + one try per replaceAfterPolls polls at most
	assert.LessOrEqual(t, c.attempts, 1+50/replaceAfterPolls)
	assert.Greater(t, c.attempts, 2)
}

// A direct tx (no delegator, or delegator failed) is paid by the sending key:
// not raised, not replaced.
func TestSubmitDirectNotTracked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		delegator func(t *testing.T) string
	}{
		{"no delegator", func(*testing.T) string { return "" }},
		{"delegator fails", func(t *testing.T) string { return echoDelegator(t, func(int32) bool { return true }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, c := newReplaceTest(t, g(60), outbidMarket)
			h.delegatorUrl = tc.delegator(t)
			h.mineWait = 200 * time.Millisecond

			require.ErrorIs(t, submitTest(h), errorSentinel.ErrChainMineTimeout)
			sent := c.sent()
			require.Len(t, sent, 1)
			assert.Equal(t, types.TxTypeLegacyTransaction, sent[0].Type())
			assert.Equal(t, g(60), sent[0].GasPrice())
		})
	}
}

// The delegator signed the first version but fails on the replacement: no
// direct replacement, and it isn't asked again.
func TestSubmitStopsReplacingAfterDelegatorFailure(t *testing.T) {
	var calls atomic.Int32
	h, c := newReplaceTest(t, g(27.5), outbidMarket)
	h.delegatorUrl = echoDelegator(t, func(call int32) bool { calls.Store(call); return call > 1 })
	h.mineWait = 300 * time.Millisecond

	require.ErrorIs(t, submitTest(h), errorSentinel.ErrChainMineTimeout)
	require.Len(t, c.sent(), 1)
	assert.Equal(t, int32(2), calls.Load())
}

// A delegator that hangs on the replacement doesn't hold the wait past its
// deadline.
func TestSubmitReplacementDelegatorBoundedByDeadline(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		var p struct {
			RawTx string `json:"rawTx"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		_ = json.NewEncoder(w).Encode(map[string]string{"signedRawTx": p.RawTx})
	}))
	defer server.Close()
	defer close(release)

	h, _ := newReplaceTest(t, g(27.5), outbidMarket)
	h.delegatorUrl = server.URL
	h.mineWait = 300 * time.Millisecond

	start := time.Now()
	err := submitTest(h)
	require.ErrorIs(t, err, errorSentinel.ErrChainMineTimeout)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// slowReceiptClient hangs on one hash's receipt, has one for another.
type slowReceiptClient struct {
	*slowFakeClient
	slow, mined common.Hash
}

func (c *slowReceiptClient) TransactionReceipt(ctx context.Context, h common.Hash) (*types.Receipt, error) {
	switch h {
	case c.slow:
		<-ctx.Done()
		return nil, ctx.Err()
	case c.mined:
		return &types.Receipt{Status: types.ReceiptStatusSuccessful}, nil
	}
	return nil, kaia.NotFound
}

// A slow receipt lookup doesn't skip the other versions.
func TestMinedReceiptTimeoutPerHash(t *testing.T) {
	h, _ := newTimedOutTest(t, &slowFakeClient{next: 101})
	h.client = &slowReceiptClient{slowFakeClient: &slowFakeClient{}, slow: common.Hash{1}, mined: common.Hash{2}}
	assert.NotNil(t, h.minedReceipt(context.Background(), common.Hash{1}, common.Hash{2}))
}

// The shared lookup doesn't use the asking caller's context: a cancelled
// one doesn't fail (and cache a failure) for everyone.
func TestMarketIgnoresCallerContext(t *testing.T) {
	src := &fakePrices{history: outbidMarket}
	p := newTestPricer(src, 250)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m, err := p.market(ctx)
	require.NoError(t, err)
	assert.Equal(t, g(208), m.price)
	assert.Equal(t, g(25), p.lowerBoundPrice(ctx))
}
