package helper

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/metrics/submission"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/client"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/common/hexutil"
	"github.com/kaiachain/kaia/networks/rpc"
	"github.com/rs/zerolog/log"
)

// Gas price tracking (issue #3122). Kaia charges the full offered gas price
// and includes txs by price, so a tx priced just before a burst waits until
// the burst is over, and so does every later tx of the same account. The node
// therefore:
//   - prices a tx at least at what recent busy blocks accepted, when Kaia's
//     suggested price shows the network is busy, and
//   - replaces a tx that is outbid while it waits, with the same nonce and a
//     higher price.
//
// When calm (suggested price at the lower bound plus Kaia's 10 % buffer) it
// adds no RPC call: prices come from eth_gasPrice as before.

const (
	// EnvGasPriceCap caps the price this node raises a tx to, in gkei.
	// It never lowers the price Kaia suggests.
	EnvGasPriceCap = "SUBMISSION_GAS_PRICE_CAP_GKEI"
	// defaultGasPriceCapGkei bounds what a burst can cost: at 250 gkei a
	// 4M gas batch costs 1 KAIA, against 0.11 at the 27.5 gkei calm price.
	defaultGasPriceCapGkei = 250
	// defaultLowerBoundGkei is Kaia's base fee lower bound, used when
	// kaia_lowerBoundGasPrice can't be read.
	defaultLowerBoundGkei = 25

	// marketBlocks is how many recent blocks set the market price.
	marketBlocks = 3
	// marketPercentile is the price percentile of a block that counts as
	// accepted: a tx at its median got in, one at its 10th percentile not
	// always (replay of 2026-12-16).
	marketPercentile = 50
	// busyGasUsedRatio: a block at least this full counts as busy.
	busyGasUsedRatio = 0.5
	// marketCacheTTL lets concurrent txs share one fee history per block.
	marketCacheTTL = 500 * time.Millisecond
	// marketRetry: after a failed fee history lookup, callers get the error
	// without a call for this long.
	marketRetry = 5 * time.Second
	// priceLookupTimeout bounds each fee history or lower bound lookup.
	priceLookupTimeout = 2 * time.Second
	// lowerBoundRetry: after a failed lower bound lookup the default is used
	// this long, so a provider without the call costs no call per send.
	lowerBoundRetry = 10 * time.Minute

	// minePollInterval is how often a sent tx is checked, as bind.WaitMined.
	minePollInterval = time.Second
	// replaceAfterPolls: a tx is replaced at the earliest after this many
	// polls without a receipt, so a tx that only needs one block isn't.
	replaceAfterPolls = 2
)

var gkei = big.NewInt(1_000_000_000)

// priceSource is the part of a client the gas price tracking needs. Only the
// Kaia client has it; without it a tx is priced and sent as before.
type priceSource interface {
	FeeHistory(ctx context.Context, blocks int, percentiles []float64) (*feeHistory, error)
	LowerBoundGasPrice(ctx context.Context) (*big.Int, error)
}

type feeHistory struct {
	OldestBlock  *hexutil.Big     `json:"oldestBlock"`
	Reward       [][]*hexutil.Big `json:"reward"`
	BaseFee      []*hexutil.Big   `json:"baseFeePerGas"`
	GasUsedRatio []float64        `json:"gasUsedRatio"`
}

// kaiaClient is the Kaia client plus the RPC calls it has no method for.
type kaiaClient struct {
	*client.Client
	rpc *rpc.Client
}

func (c *kaiaClient) FeeHistory(ctx context.Context, blocks int, percentiles []float64) (*feeHistory, error) {
	var h feeHistory
	if err := c.rpc.CallContext(ctx, &h, "kaia_feeHistory", hexutil.Uint(blocks), "latest", percentiles); err != nil {
		return nil, err
	}
	return &h, nil
}

func (c *kaiaClient) LowerBoundGasPrice(ctx context.Context) (*big.Int, error) {
	var p hexutil.Big
	if err := c.rpc.CallContext(ctx, &p, "kaia_lowerBoundGasPrice"); err != nil {
		return nil, err
	}
	return (*big.Int)(&p), nil
}

// market is what recent blocks tell about the price a tx needs.
type market struct {
	// price recent busy blocks accepted (their median), nil if they were calm
	price *big.Int
	// base fee of the next block
	nextBaseFee *big.Int
}

type gasPricer struct {
	source priceSource // nil: no tracking
	cap    *big.Int

	// fetchMu serializes the RPC lookups, so concurrent callers make one
	// call and the rest read its result; mu guards the fields below and is
	// never held across an RPC.
	fetchMu           sync.Mutex
	mu                sync.Mutex
	lowerBound        *big.Int
	lowerBoundRetryAt time.Time
	marketAt          time.Time
	last              *market
	lastErr           error
	now               func() time.Time
}

func newGasPricer(c utils.ClientInterface) *gasPricer {
	p := &gasPricer{cap: gasPriceCap(), now: time.Now}
	if s, ok := c.(priceSource); ok {
		p.source = s
	}
	return p
}

func gasPriceCap() *big.Int {
	capGkei := int64(defaultGasPriceCapGkei)
	if raw := os.Getenv(EnvGasPriceCap); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err == nil && v > 0 {
			capGkei = v
		} else {
			log.Warn().Str("value", raw).Msgf("invalid %s, using %d", EnvGasPriceCap, defaultGasPriceCapGkei)
		}
	}
	return new(big.Int).Mul(big.NewInt(capGkei), gkei)
}

// calmPrice is what Kaia suggests when the next base fee is at its lower
// bound: lower bound + 10 %. Any higher suggestion means the network is busy.
func (p *gasPricer) calmPrice(ctx context.Context) *big.Int {
	return mulPercent(p.lowerBoundPrice(ctx), 110)
}

// lowerBoundPrice is Kaia's base fee lower bound, read once; after a failed
// read defaultLowerBoundGkei for lowerBoundRetry.
func (p *gasPricer) lowerBoundPrice(ctx context.Context) *big.Int {
	if lb, ok := p.cachedLowerBound(); ok {
		return lb
	}
	p.fetchMu.Lock()
	defer p.fetchMu.Unlock()
	if lb, ok := p.cachedLowerBound(); ok { // read while waiting
		return lb
	}

	// shared by every caller: not bound to the context of the one asking
	lookupCtx, cancel := context.WithTimeout(context.Background(), priceLookupTimeout)
	defer cancel()
	lb, err := p.source.LowerBoundGasPrice(lookupCtx)

	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil || lb == nil || lb.Sign() <= 0 {
		p.lowerBoundRetryAt = p.now().Add(lowerBoundRetry)
		log.Warn().Err(err).Str("Player", "ChainHelper").Msgf("failed to read gas price lower bound, using %d gkei for %s", defaultLowerBoundGkei, lowerBoundRetry)
		return defaultLowerBound()
	}
	p.lowerBound = lb
	return lb
}

// cachedLowerBound returns the lower bound if known, or the default while a
// failed read waits for its retry.
func (p *gasPricer) cachedLowerBound() (*big.Int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lowerBound != nil {
		return p.lowerBound, true
	}
	if p.now().Before(p.lowerBoundRetryAt) {
		return defaultLowerBound(), true
	}
	return nil, false
}

func defaultLowerBound() *big.Int {
	return new(big.Int).Mul(big.NewInt(defaultLowerBoundGkei), gkei)
}

// initialPrice is the price of a new tx, given Kaia's suggestion: the
// suggestion, raised to the market price (at most the cap) when busy. Not
// above it: when our own txs set a block's median, a markup would raise our
// next price by itself, block after block.
func (p *gasPricer) initialPrice(ctx context.Context, suggested *big.Int) *big.Int {
	if p == nil || p.source == nil || suggested.Cmp(p.calmPrice(ctx)) <= 0 {
		return suggested
	}
	m, err := p.market(ctx)
	if err != nil || m.price == nil {
		return suggested
	}
	return bigMax(suggested, bigMin(p.cap, m.price))
}

// replacementPrice returns the price to replace a waiting tx priced at
// current with, or nil to keep waiting: only when outbid, and only by at
// least 10 % (no replacing for a few wei; Kaia takes any higher price).
func (p *gasPricer) replacementPrice(ctx context.Context, current *big.Int) *big.Int {
	if p == nil || p.source == nil {
		return nil
	}
	m, err := p.market(ctx)
	if err != nil {
		return nil
	}
	need := m.nextBaseFee
	if m.price != nil {
		need = bigMax(need, m.price)
	}
	if need.Cmp(current) <= 0 {
		return nil
	}
	target := bigMin(p.cap, mulPercent(need, 110))
	if target.Cmp(mulPercent(current, 110)) < 0 {
		return nil
	}
	return target
}

// market reads the last blocks' fee history: one call per marketCacheTTL,
// shared by concurrent callers; a failure is returned without a call for
// marketRetry.
func (p *gasPricer) market(ctx context.Context) (*market, error) {
	if m, ok, err := p.cachedMarket(); ok {
		return m, err
	}
	p.fetchMu.Lock()
	defer p.fetchMu.Unlock()
	if m, ok, err := p.cachedMarket(); ok { // read while waiting
		return m, err
	}

	// shared by every caller: not bound to the context of the one asking
	lookupCtx, cancel := context.WithTimeout(context.Background(), priceLookupTimeout)
	defer cancel()
	h, err := p.source.FeeHistory(lookupCtx, marketBlocks, []float64{marketPercentile})
	var m *market
	if err == nil {
		m, err = marketFrom(h)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.last, p.lastErr, p.marketAt = m, err, p.now()
	if err != nil {
		log.Warn().Err(err).Str("Player", "ChainHelper").Msgf("failed to read fee history, retry in %s", marketRetry)
	}
	return m, err
}

// cachedMarket returns the last lookup's result while it is fresh.
func (p *gasPricer) cachedMarket() (*market, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.marketAt.IsZero() {
		return nil, false, nil
	}
	age := p.now().Sub(p.marketAt)
	if p.lastErr != nil && age < marketRetry {
		return nil, true, p.lastErr
	}
	if p.lastErr == nil && age < marketCacheTTL {
		return p.last, true, nil
	}
	return nil, false, nil
}

var (
	errBadFeeHistory = errors.New("malformed fee history")
	// errNoReplacement: reprice gives up on replacing this tx
	errNoReplacement = errors.New("no replacement")
)

// marketFrom takes the highest median price of the recent blocks at least
// half full. A less full block's median says little: a few txs overpaying,
// or this node's own txs (the median is gas-weighted, and a batch of ours is
// most of the gas of a light block). Without such a block only the next base
// fee counts.
func marketFrom(h *feeHistory) (*market, error) {
	n := len(h.GasUsedRatio)
	if n == 0 || len(h.BaseFee) != n+1 || len(h.Reward) != n || h.BaseFee[n] == nil {
		return nil, errBadFeeHistory
	}
	m := &market{nextBaseFee: (*big.Int)(h.BaseFee[n])}
	for i, ratio := range h.GasUsedRatio {
		if ratio < busyGasUsedRatio || len(h.Reward[i]) == 0 || h.BaseFee[i] == nil || h.Reward[i][0] == nil {
			continue
		}
		price := new(big.Int).Add((*big.Int)(h.BaseFee[i]), (*big.Int)(h.Reward[i][0]))
		if m.price == nil || price.Cmp(m.price) > 0 {
			m.price = price
		}
	}
	return m, nil
}

// sendAndWait sends tx and waits up to utils.DEFAULT_MINE_WAIT_TIME for it,
// or a replacement, to be mined. reprice builds the same tx at another gas
// price. The result is as utils.SubmitRawTx's, refined by checkTimedOut.
func (t *ChainHelper) sendAndWait(ctx context.Context, purpose string, tx *types.Transaction, reprice func(context.Context, *big.Int) (*types.Transaction, error)) error {
	start := time.Now()
	err := t.client.SendTransaction(ctx, tx)
	submission.ObserveStep(purpose, submission.StepSend, time.Since(start))
	if err != nil {
		log.Error().Str("Player", "ChainHelper").Err(err).Msg("failed to send tx")
		return err
	}
	start = time.Now()
	defer func() { submission.ObserveStep(purpose, submission.StepMine, time.Since(start)) }()
	sent := []*types.Transaction{tx} // accepted versions, by gas price
	// every version, also replacements whose send failed: an ambiguous error
	// (e.g. a timeout) may still have put it in the pool
	tried := []common.Hash{tx.Hash()}

	mineWait, pollInterval := t.mineWait, t.pollInterval
	if mineWait <= 0 {
		mineWait = utils.DEFAULT_MINE_WAIT_TIME
	}
	if pollInterval <= 0 {
		pollInterval = minePollInterval
	}
	waitCtx, cancel := context.WithTimeout(ctx, mineWait)
	defer cancel()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	polls := 0
	for {
		select {
		case <-waitCtx.Done():
			err := waitCtx.Err()
			log.Error().Str("Player", "ChainHelper").Err(err).Msg("failed to wait for tx to be mined")
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				last := sent[len(sent)-1]
				return t.checkTimedOut(ctx, last, fmt.Errorf("%w: %w", errorSentinel.ErrChainMineTimeout, err), others(tried, last.Hash())...)
			}
			return err
		case <-ticker.C:
		}

		polls++
		if receipt := t.anyReceipt(waitCtx, tried); receipt != nil {
			if receipt.Status != types.ReceiptStatusSuccessful {
				log.Error().Str("tx", receipt.TxHash.String()).Msg("tx failed")
				return errorSentinel.ErrChainTransactionFail
			}
			recordPrices(ctx, receipt)
			return nil
		}
		if polls < replaceAfterPolls {
			continue
		}

		if reprice == nil {
			continue
		}
		current := sent[len(sent)-1]
		price := t.prices.replacementPrice(waitCtx, current.GasPrice())
		if price == nil {
			continue
		}
		// a failed build or send waits replaceAfterPolls polls before the
		// next try, as a sent replacement does
		polls = 0
		replacement, err := reprice(waitCtx, price)
		if errors.Is(err, errNoReplacement) {
			reprice = nil
			continue
		}
		if err != nil {
			log.Warn().Str("Player", "ChainHelper").Err(err).Msg("failed to build replacement tx")
			continue
		}
		if !slices.Contains(tried, replacement.Hash()) {
			tried = append(tried, replacement.Hash())
		}
		if err := t.client.SendTransaction(waitCtx, replacement); err != nil {
			// e.g. nonce too low: an earlier version was mined, found on the next poll
			log.Warn().Str("Player", "ChainHelper").Err(err).Msg("failed to send replacement tx")
			continue
		}
		log.Info().Str("Player", "ChainHelper").Uint64("nonce", current.Nonce()).
			Str("from", current.GasPrice().String()).Str("to", price.String()).Msg("outbid, replaced tx at a higher gas price")
		submission.RecordReplacement(purpose)
		sent = append(sent, replacement)
	}
}

// anyReceipt returns the receipt of whichever version of a tx was mined,
// looking all of them up at once so a slow lookup doesn't hold the others.
func (t *ChainHelper) anyReceipt(ctx context.Context, versions []common.Hash) *types.Receipt {
	if len(versions) == 1 {
		return t.receiptWithin(ctx, versions[0], timedOutLookupTimeout)
	}
	found := make([]*types.Receipt, len(versions))
	var wg sync.WaitGroup
	for i, h := range versions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			found[i] = t.receiptWithin(ctx, h, timedOutLookupTimeout)
		}()
	}
	wg.Wait()
	for _, r := range found {
		if r != nil {
			return r
		}
	}
	return nil
}

// others returns hashes without h.
func others(hashes []common.Hash, h common.Hash) []common.Hash {
	out := make([]common.Hash, 0, len(hashes))
	for _, x := range hashes {
		if x != h {
			out = append(out, x)
		}
	}
	return out
}

func mulPercent(x *big.Int, pct int64) *big.Int {
	r := new(big.Int).Mul(x, big.NewInt(pct))
	return r.Div(r, big.NewInt(100))
}

func bigMax(a, b *big.Int) *big.Int {
	if a.Cmp(b) >= 0 {
		return a
	}
	return b
}

func bigMin(a, b *big.Int) *big.Int {
	if a.Cmp(b) <= 0 {
		return a
	}
	return b
}
