// Package onchain exports the on-chain state of every data feed as Prometheus
// metrics. It reads FeedUpdated events of all feeds with one eth_getLogs call
// per poll, so alerting and dashboards do not depend on an indexer.
package onchain

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"sort"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/rpcdial"
	"bisonai.com/orakl/node/pkg/chain/utils"
	"bisonai.com/orakl/node/pkg/checker"
	"bisonai.com/orakl/node/pkg/utils/configfetch"
	"bisonai.com/orakl/node/pkg/utils/configreload"
	kaia "github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/accounts/abi"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/common/math"
	"github.com/kaiachain/kaia/crypto"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/errgroup"
)

const (
	// CheckerName labels orakl_sentinel_checker_failures_total.
	CheckerName = "onchain"

	IntervalEnv         = "ONCHAIN_CHECK_INTERVAL"
	DefaultPollInterval = 10 * time.Second
	// MaxBlockRange bounds the blocks one poll reads. After a longer outage the reader
	// skips ahead; every feed updates well within this window (~1000 s).
	MaxBlockRange = 1000
	// pollChunk bounds one eth_getLogs call. Progress is kept per chunk, so a
	// catch-up too slow for one poll deadline continues on the next poll.
	pollChunk = 100
	// rpcConcurrency bounds parallel eth_calls when (re)loading feeds and
	// parallel header reads per poll.
	rpcConcurrency = 8
	// minPollTimeout is the smallest per-poll deadline, so a catch-up poll over
	// MaxBlockRange blocks can finish even with a short interval.
	minPollTimeout = 30 * time.Second
	// defaultApplyTimeout bounds one ApplyConfigs (all of its eth_calls).
	defaultApplyTimeout = 2 * time.Minute
)

// hup is registered once at process start, so SIGHUP is never fatal and a
// restarted checker keeps receiving it.
var hup = configreload.NotifyHUP()

// Config is the subset of an orakl-config feed entry the reader needs.
type Config struct {
	Name           string `json:"name"`
	SubmitInterval *int   `json:"submitInterval"` // milliseconds
}

type chainClient interface {
	BlockNumber(ctx context.Context) (*big.Int, error)
	FilterLogs(ctx context.Context, q kaia.FilterQuery) ([]types.Log, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	CallContract(ctx context.Context, call kaia.CallMsg, blockNumber *big.Int) ([]byte, error)
}

type feed struct {
	name     string
	address  common.Address
	interval time.Duration
}

type Reader struct {
	client chainClient
	proxy  common.Address

	feedsABI       *abi.ABI
	latestRoundABI *abi.ABI
	applyTimeout   time.Duration

	mu        sync.Mutex
	byAddress map[common.Address]feed
	addrCache map[string]common.Address
	lastBlock uint64
}

// Start runs the reader until ctx is done. Env: JSON_RPC_URL,
// SUBMISSION_PROXY_CONTRACT, CHAIN (default kairos), ONCHAIN_CHECK_INTERVAL.
func Start(ctx context.Context) error {
	rpcURL, err := checker.RPCURL()
	if err != nil {
		return err
	}
	proxy := os.Getenv("SUBMISSION_PROXY_CONTRACT")
	if proxy == "" {
		return fmt.Errorf("%w: SUBMISSION_PROXY_CONTRACT not found", checker.ErrConfig)
	}
	chain := os.Getenv("CHAIN")
	if chain == "" {
		chain = "kairos"
	}

	c, err := rpcdial.DialClient(ctx, rpcURL)
	if err != nil {
		return fmt.Errorf("dial rpc: %w", err)
	}
	defer c.Close()

	r, err := NewReader(c, common.HexToAddress(proxy))
	if err != nil {
		return err
	}

	path := configfetch.FeedsPath(chain)
	configs, err := configfetch.Get[[]Config](ctx, path)
	if err != nil {
		return fmt.Errorf("fetch feed config: %w", err)
	}
	return r.start(ctx, path, configs)
}

// start loads configs, follows their reloads and polls until ctx is done.
func (r *Reader) start(ctx context.Context, path string, configs []Config) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
		r.deleteMetrics()
	}()
	// A slow RPC may need more than one deadline: go on while each attempt gets
	// further (a restart would begin from scratch).
	for {
		before := r.progress(configs)
		err := r.ApplyConfigs(ctx, configs)
		if err == nil {
			break
		}
		if !errors.Is(err, context.DeadlineExceeded) || r.progress(configs) == before {
			return err
		}
		log.Warn().Str("Player", "OnchainChecker").Err(err).Msg("loading feeds is slow, continuing")
	}

	reloader := configreload.New(path, len(configs), func(c Config) string { return c.Name }, r.ApplyConfigs)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = checker.Run(ctx, CheckerName, func(ctx context.Context) error {
			reloader.Run(ctx, configreload.Interval(), hup)
			return nil
		})
	}()

	interval := pollInterval()
	log.Info().Str("Player", "OnchainChecker").Int("feeds", len(configs)).Dur("interval", interval).Msg("on-chain reader started")

	r.run(ctx, interval, pollTimeout(interval))
	return nil
}

// progress counts the resolved addresses and seeded feeds.
func (r *Reader) progress(configs []Config) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.addrCache)
	for _, c := range configs {
		if _, seeded := answers.get(c.Name); seeded {
			n++
		}
	}
	return n
}

// pollTimeout bounds one Poll (all of its RPC calls) so a hung call cannot
// stop the loop: 4/5 of the interval, but at least minPollTimeout so a
// catch-up poll is not cut off every time. A poll running past the interval
// only delays the next tick.
func pollTimeout(interval time.Duration) time.Duration {
	return max(interval*4/5, minPollTimeout)
}

// run polls every interval, each poll bounded by timeout, until ctx is done.
func (r *Reader) run(ctx context.Context, interval, timeout time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		pollCtx, cancel := context.WithTimeout(ctx, timeout)
		err := r.Poll(pollCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Warn().Str("Player", "OnchainChecker").Err(err).Msg("poll failed, retrying next tick")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func pollInterval() time.Duration {
	v := os.Getenv(IntervalEnv)
	if v == "" {
		return DefaultPollInterval
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Warn().Str("value", v).Msg("invalid " + IntervalEnv + ", using default")
		return DefaultPollInterval
	}
	return d
}

func NewReader(c chainClient, proxy common.Address) (*Reader, error) {
	feedsABI, err := utils.GenerateViewABI("feeds", "bytes32", "address")
	if err != nil {
		return nil, err
	}
	latestRoundABI, err := utils.GenerateViewABI("latestRoundData", "", "uint64,int256,uint256")
	if err != nil {
		return nil, err
	}
	return &Reader{
		client:         c,
		proxy:          proxy,
		feedsABI:       feedsABI,
		latestRoundABI: latestRoundABI,
		applyTimeout:   defaultApplyTimeout,
		byAddress:      map[common.Address]feed{},
		addrCache:      map[string]common.Address{},
	}, nil
}

// ApplyConfigs resolves feed addresses via SubmissionProxy.feeds(keccak256(name))
// and seeds metrics from latestRoundData. Feeds that are not registered on-chain
// are skipped; feeds that disappeared from the config are dropped. Resolved
// addresses are cached, so a reload only queries new names and feeds without a
// value yet. It fails if no feed is registered (there would be nothing to
// monitor) or after applyTimeout; calling it again continues where it stopped.
func (r *Reader) ApplyConfigs(ctx context.Context, configs []Config) error {
	ctx, cancel := context.WithTimeout(ctx, r.applyTimeout)
	defer cancel()
	addrs := make([]common.Address, len(configs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(rpcConcurrency)
	for i, cfg := range configs {
		r.mu.Lock()
		cached, ok := r.addrCache[cfg.Name]
		r.mu.Unlock()
		if ok {
			addrs[i] = cached
			continue
		}
		g.Go(checker.Safe(CheckerName, func() error {
			addr, err := r.resolve(gctx, cfg.Name)
			if err != nil {
				rpcErrorsCounter.WithLabelValues("feeds").Inc()
				return fmt.Errorf("resolve %s: %w", cfg.Name, err)
			}
			addrs[i] = addr
			if addr != (common.Address{}) { // may be registered later
				r.mu.Lock()
				r.addrCache[cfg.Name] = addr
				r.mu.Unlock()
			}
			return nil
		}))
	}
	if err := g.Wait(); err != nil {
		return err
	}

	next := make(map[common.Address]feed, len(configs))
	for i, cfg := range configs {
		if addrs[i] == (common.Address{}) {
			log.Warn().Str("Player", "OnchainChecker").Str("feed", cfg.Name).Msg("feed not registered in SubmissionProxy, skipping")
			continue
		}
		f := feed{name: cfg.Name, address: addrs[i]}
		if cfg.SubmitInterval != nil {
			f.interval = time.Duration(*cfg.SubmitInterval) * time.Millisecond
		}
		next[addrs[i]] = f
	}
	if len(next) == 0 {
		return fmt.Errorf("none of %d configured feeds is registered in SubmissionProxy", len(configs))
	}

	r.mu.Lock()
	prev := r.byAddress
	r.byAddress = next
	r.mu.Unlock()

	for addr, f := range prev {
		if n, ok := next[addr]; !ok || n.name != f.name {
			deleteFeedMetrics(f.name)
		}
	}

	var seeds errgroup.Group
	seeds.SetLimit(rpcConcurrency)
	for _, f := range next {
		expectedIntervalGauge.WithLabelValues(f.name).Set(f.interval.Seconds())
		if _, seeded := answers.get(f.name); seeded {
			continue
		}
		seeds.Go(checker.Safe(CheckerName, func() error {
			if err := r.seed(ctx, f); err != nil {
				rpcErrorsCounter.WithLabelValues("latestRoundData").Inc()
				log.Warn().Str("Player", "OnchainChecker").Str("feed", f.name).Err(err).Msg("latestRoundData failed")
			}
			return nil
		}))
	}
	_ = seeds.Wait()
	feedsGauge.Set(float64(len(next)))
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("seed feeds: %w", err)
	}
	return nil
}

// deleteMetrics drops the per-feed series: nobody updates them once the reader
// stopped, so every feed would look stale on-chain.
func (r *Reader) deleteMetrics() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.byAddress {
		deleteFeedMetrics(f.name)
	}
	feedsGauge.Set(0)
}

func (r *Reader) resolve(ctx context.Context, name string) (common.Address, error) {
	out, err := r.call(ctx, r.feedsABI, "feeds", r.proxy, crypto.Keccak256Hash([]byte(name)))
	if err != nil {
		return common.Address{}, err
	}
	addr, ok := out[0].(common.Address)
	if !ok {
		return common.Address{}, fmt.Errorf("unexpected feeds() output %T", out[0])
	}
	return addr, nil
}

func (r *Reader) seed(ctx context.Context, f feed) error {
	out, err := r.call(ctx, r.latestRoundABI, "latestRoundData", f.address)
	if err != nil {
		return err
	}
	answer, ok1 := out[1].(*big.Int)
	updatedAt, ok2 := out[2].(*big.Int)
	if !ok1 || !ok2 {
		return fmt.Errorf("unexpected latestRoundData output")
	}
	if updatedAt.Sign() == 0 {
		return nil // never updated
	}
	answers.set(f.name, bigToFloat(answer), updatedAt.Int64())
	updatedGauge.WithLabelValues(f.name).Set(float64(updatedAt.Int64()))
	return nil
}

func (r *Reader) call(ctx context.Context, a *abi.ABI, method string, to common.Address, args ...interface{}) ([]interface{}, error) {
	data, err := a.Pack(method, args...)
	if err != nil {
		return nil, err
	}
	res, err := r.client.CallContract(ctx, kaia.CallMsg{To: &to, Data: data}, nil)
	if err != nil {
		return nil, err
	}
	out, err := a.Unpack(method, res)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s: empty output", method)
	}
	return out, nil
}

// Poll processes FeedUpdated logs from the last processed block up to head.
// On error the finished chunks are kept and the rest is retried next time.
func (r *Reader) Poll(ctx context.Context) error {
	headBig, err := r.client.BlockNumber(ctx)
	if err != nil {
		rpcErrorsCounter.WithLabelValues("blockNumber").Inc()
		return err
	}
	head := headBig.Uint64()

	r.mu.Lock()
	addrs := make([]common.Address, 0, len(r.byAddress))
	for a := range r.byAddress {
		addrs = append(addrs, a)
	}
	from := r.lastBlock + 1
	if r.lastBlock == 0 {
		from = head // first poll: state already seeded by latestRoundData
	}
	r.mu.Unlock()

	if len(addrs) == 0 || from > head {
		lastPollSuccessGauge.SetToCurrentTime()
		return nil
	}
	if head-from+1 > MaxBlockRange {
		log.Warn().Str("Player", "OnchainChecker").Uint64("from", from).Uint64("head", head).Msg("block gap too large, skipping ahead")
		from = head - MaxBlockRange + 1
	}

	for start := from; start <= head; start += pollChunk {
		if err := r.pollRange(ctx, addrs, start, min(start+pollChunk-1, head)); err != nil {
			return err
		}
	}
	lastPollSuccessGauge.SetToCurrentTime()
	return nil
}

// pollRange processes the logs of blocks from..to and advances lastBlock.
func (r *Reader) pollRange(ctx context.Context, addrs []common.Address, from, to uint64) error {
	logs, err := r.client.FilterLogs(ctx, kaia.FilterQuery{
		FromBlock: new(big.Int).SetUint64(from),
		ToBlock:   new(big.Int).SetUint64(to),
		Addresses: addrs,
		Topics:    [][]common.Hash{{utils.FeedUpdatedTopic}},
	})
	if err != nil {
		rpcErrorsCounter.WithLabelValues("getLogs").Inc()
		return err
	}

	times, err := r.blockTimes(ctx, logs)
	if err != nil {
		rpcErrorsCounter.WithLabelValues("getBlockHeader").Inc()
		return err
	}

	func() {
		r.mu.Lock()
		defer r.mu.Unlock() // a panic must not leave r locked for deleteMetrics
		r.processLogs(logs, times)
		r.lastBlock = to
	}()

	lastBlockGauge.Set(float64(to))
	return nil
}

func (r *Reader) blockTimes(ctx context.Context, logs []types.Log) (map[uint64]int64, error) {
	blocks := map[uint64]struct{}{}
	for _, l := range logs {
		blocks[l.BlockNumber] = struct{}{}
	}
	var mu sync.Mutex
	times := make(map[uint64]int64, len(blocks))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(rpcConcurrency)
	for n := range blocks {
		g.Go(checker.Safe(CheckerName, func() error {
			h, err := r.client.HeaderByNumber(gctx, new(big.Int).SetUint64(n))
			if err != nil {
				return err
			}
			at := h.Time.Int64() // may panic: not under mu
			mu.Lock()
			times[n] = at
			mu.Unlock()
			return nil
		}))
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return times, nil
}

// processLogs applies logs in chain order. Caller holds r.mu.
func (r *Reader) processLogs(logs []types.Log, times map[uint64]int64) {
	sort.Slice(logs, func(i, j int) bool {
		if logs[i].BlockNumber != logs[j].BlockNumber {
			return logs[i].BlockNumber < logs[j].BlockNumber
		}
		return logs[i].Index < logs[j].Index
	})
	for _, l := range logs {
		if l.Removed || len(l.Topics) < 2 || l.Topics[0] != utils.FeedUpdatedTopic {
			continue
		}
		f, ok := r.byAddress[l.Address]
		if !ok {
			continue
		}
		answers.set(f.name, bigToFloat(decodeAnswer(l.Topics[1])), times[l.BlockNumber])
		updatedGauge.WithLabelValues(f.name).Set(float64(times[l.BlockNumber]))
		updatesCounter.WithLabelValues(f.name).Inc()
	}
}

// decodeAnswer reads the indexed int256 answer (two's complement topic).
func decodeAnswer(topic common.Hash) *big.Int {
	return math.S256(new(big.Int).SetBytes(topic.Bytes()))
}

func bigToFloat(x *big.Int) float64 {
	f, _ := new(big.Float).SetInt(x).Float64()
	return f
}
