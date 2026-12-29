package fetcher

import (
	"context"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"bisonai.com/orakl/node/pkg/bus"
	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/utils/reducer"
	"bisonai.com/orakl/node/pkg/websocketfetcher"
)

const (
	DECIMALS                      = 8
	DefaultMedianRatio            = 0.05
	DefaultLocalAggregateInterval = 200 * time.Millisecond
	MaxOutlierRemovalRatio        = 0.25

	// MidMaxSpreadRatio is the widest (ask-bid)/mid at which a book mid is
	// used (priceSource "mid"); wider books fall back to the last trade.
	MidMaxSpreadRatio = 0.02
	// MidHollowDropMinSources is the fewest feeds that must remain for
	// hollow-book feeds to be dropped (priceSource "mid"); below it they all
	// keep their last trade, e.g. 1-tick books of coarse-tick KRW pairs. The
	// Job quorum (half of the config's feeds) must remain as well.
	MidHollowDropMinSources = 2
	// MidBookMaxAge is how long an unchanged book still gives a usable mid.
	MidBookMaxAge = 5 * time.Minute
	// DexMaxMissedPolls is the age limit of a DEX feed, in poll intervals.
	DexMaxMissedPolls = 10
	// QuorumWarnInterval is the minimum time between two "stopped publishing"
	// warnings of a config, for thin pairs that keep crossing the quorum.
	QuorumWarnInterval = 30 * time.Minute
	// PriceSourceMid selects book mid prices in Config.PriceSource.
	PriceSourceMid = nodeconfig.PriceSourceMid
)

type Feed = types.Feed
type FeedData = types.FeedData
type LocalAggregate = types.LocalAggregate
type Proxy = types.Proxy
type LatestFeedDataMap = types.LatestFeedDataMap

type Config = nodeconfig.Config

// LocalAggregateValueMap is a process-wide cache of the most recent raw
// aggregate value (pre-decimals) for each config, keyed by config name.
//
// It exists to support synthetic configs whose value is derived by
// multiplying their own aggregated feed value by another config's
// aggregate, or dividing by it with MultiplyByReciprocal (e.g. KAIA-KRW =
// KAIA-USDT / KRW-USD, since KRW-USD is USD per KRW).  The value is the
// floating-point aggregate emitted by LocalAggregator, before
// applyDecimals is applied, so consumers can multiply directly without
// having to reverse the decimal scaling.
type LocalAggregateValueMap struct {
	Mu   sync.RWMutex
	Data map[string]LocalAggregateValueEntry
}

type LocalAggregateValueEntry struct {
	Value     float64
	Timestamp time.Time
}

func NewLocalAggregateValueMap() *LocalAggregateValueMap {
	return &LocalAggregateValueMap{
		Data: make(map[string]LocalAggregateValueEntry),
	}
}

// Set stores value unless ctx, that of the aggregator it is from, is done: after
// a stop and a Delete, no late value of the stopped aggregator appears.
func (m *LocalAggregateValueMap) Set(ctx context.Context, name string, value float64) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	m.Data[name] = LocalAggregateValueEntry{Value: value, Timestamp: time.Now()}
}

func (m *LocalAggregateValueMap) Delete(name string) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	delete(m.Data, name)
}

func (m *LocalAggregateValueMap) Get(name string) (LocalAggregateValueEntry, bool) {
	m.Mu.RLock()
	defer m.Mu.RUnlock()
	v, ok := m.Data[name]
	return v, ok
}

type Fetcher struct {
	Config
	Feeds []Feed

	cancel            context.CancelFunc
	isRunning         bool
	latestFeedDataMap *LatestFeedDataMap
	circuitBreakers   *circuitBreakerMap
	// fetchAtStart: Run fetches at once, not only after one interval
	fetchAtStart bool
}

// states of LocalAggregator.quorum; the zero value is "never met", quorumLost
// means the loss was logged
const (
	quorumMet int32 = iota + 1
	quorumLost
)

type LocalAggregator struct {
	Config
	Feeds []Feed

	cancel    context.CancelFunc
	isRunning bool
	bus       *bus.MessageBus

	latestFeedDataMap      *LatestFeedDataMap
	localAggregateValueMap *LocalAggregateValueMap

	staleFeeds  staleFeedLog
	frozenFeeds frozenFeedTracker
	hollowFeeds hollowFeedLog
	loneFeedOld atomic.Bool
	quorum      atomic.Int32
	// unix nanoseconds of the last logged loss
	quorumWarnedAt atomic.Int64
}

type App struct {
	Bus                    *bus.MessageBus
	Configs                *nodeconfig.Store
	Fetchers               map[int32]*Fetcher
	LocalAggregators       map[int32]*LocalAggregator
	WebsocketFetcher       *websocketfetcher.App
	LatestFeedDataMap      *LatestFeedDataMap
	LocalAggregateValueMap *LocalAggregateValueMap
	Proxies                []Proxy

	// lifecycleMu rejects overlapping start/stop/refresh commands, which race
	// on Fetchers/LocalAggregators and can orphan running workers.
	lifecycleMu sync.Mutex

	// interrupt ends the wait of a running update (nil: none waits)
	interruptMu sync.Mutex
	interrupt   context.CancelFunc
	// waiting: a command interrupted an update and is next; others are rejected
	waiting atomic.Bool
}

type Definition struct {
	Url      *string           `json:"url"`
	Headers  map[string]string `json:"headers"`
	Method   *string           `json:"method"`
	Reducers []reducer.Reducer `json:"reducers"`

	// dex specific
	Type           *string `json:"type"`
	ChainID        *string `json:"chainId"`
	Address        *string `json:"address"`
	PoolID         *string `json:"poolId"`
	Token0Decimals *int64  `json:"token0Decimals"`
	Token1Decimals *int64  `json:"token1Decimals"`
	Reciprocal     *bool   `json:"reciprocal"`

	// Per-feed synthetic multiplier. When MultiplyBy names another config,
	// the LocalAggregator multiplies (or divides, when MultiplyByReciprocal
	// is true) this feed's value by that config's most recent raw aggregate
	// before it joins this config's aggregation. Used when a single source
	// reports the wrong quote currency — e.g. PancakeSwap on Base reports
	// IDRX/USDC but the aggregating config is IDRX-USDT, so the feed
	// multiplies its value by USDC-USDT to land in the right pair.
	MultiplyBy           *string `json:"multiplyBy"`
	MultiplyByReciprocal *bool   `json:"multiplyByReciprocal"`
}

type ChainHelper interface {
	ReadContract(ctx context.Context, contractAddress string, functionString string, args ...interface{}) (interface{}, error)
	ChainID() *big.Int
	Close()
}
