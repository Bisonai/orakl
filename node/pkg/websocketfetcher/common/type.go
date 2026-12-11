package common

import (
	"context"
	"os"
	"sync"
	"time"
	"unicode"

	"bisonai.com/orakl/node/pkg/chain/websocketchainreader"
	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/utils/proxypool"
	"bisonai.com/orakl/node/pkg/wss"
)

const (
	DECIMALS = 8
	// WssFeedType is the definition "type" of CEX websocket feeds.
	WssFeedType         = "wss"
	VolumeCacheLifespan = 10 * time.Minute
	VolumeFetchInterval = 10000
	VolumeFetchTimeout  = 6 * time.Second

	// DefaultDexPollInterval is how often each DEX pool fetcher re-reads
	// slot0() in addition to subscribing to Swap events.  In hybrid mode
	// the WSS subscription captures real-time price changes from swaps,
	// while the poll guarantees a fresh timestamp (and value, for low
	// volume pools that rarely swap) on a predictable cadence.
	DefaultDexPollInterval = 30 * time.Second
)

// GetDexPollInterval returns the configured DEX poll interval, falling back to
// DefaultDexPollInterval if DEX_POLL_INTERVAL is unset or unparseable.
func GetDexPollInterval() time.Duration {
	raw := os.Getenv("DEX_POLL_INTERVAL")
	if raw == "" {
		return DefaultDexPollInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return DefaultDexPollInterval
	}
	return d
}

type Feed = types.Feed
type FeedData = types.FeedData

// DexFeedType is the definition "type" of a DEX factory's feeds, e.g.
// "uniswapv4" -> "Uniswapv4Pool".
func DexFeedType(name string) string {
	return capitalizeFirstLetter(name) + "Pool"
}

type FeedDefinition struct {
	Type     string `json:"type"`
	Provider string `json:"provider"`
	Base     string `json:"base"`
	Quote    string `json:"quote"`
}

type DexFeedDefinition struct {
	Type           string `json:"type"`
	Address        string `json:"address"`
	ChainId        string `json:"chainId"`
	Token0Decimals int    `json:"token0Decimals"`
	Token1Decimals int    `json:"token1Decimals"`
	Reciprocal     *bool  `json:"reciprocal"`
	// PoolID is the 32-byte Uniswap V4 pool identifier (keccak256 of the
	// PoolKey).  Populated only for type=="Uniswapv4Pool" feeds — V3-style
	// providers continue to use Address instead.
	//
	// The "Uniswapv4Pool" spelling (lowercase 'v') is what DexFeedType
	// builds when capitalizing the "uniswapv4" factory key, matching the
	// existing convention for PancakeswapPool / CapybaraPool.
	PoolID string `json:"poolId"`
}

type DexFeedDefinitionCapybara struct {
	DexFeedDefinition
	Token0Address string `json:"token0Address"`
	Token1Address string `json:"token1Address"`
	InitAmount    int64  `json:"initAmount"`
}

type FetcherConfig struct {
	FeedMaps       FeedMaps
	ProxyPool      *proxypool.Pool
	FeedDataBuffer chan *FeedData
}

type DexFetcherConfig struct {
	Feeds                []Feed
	WebsocketChainReader *websocketchainreader.ChainReader
	FeedDataBuffer       chan *FeedData
}

type FeedMaps struct {
	Combined  map[string][]int32
	Separated map[string][]int32
}

type FetcherOption func(*FetcherConfig)

func WithFeedMaps(feedMaps FeedMaps) FetcherOption {
	return func(c *FetcherConfig) {
		c.FeedMaps = feedMaps
	}
}

// WithProxyPool sets the fetcher's proxies (websocket + REST side calls);
// nil = direct.
func WithProxyPool(pool *proxypool.Pool) FetcherOption {
	return func(c *FetcherConfig) {
		c.ProxyPool = pool
	}
}

func WithFeedDataBuffer(feedDataBuffer chan *FeedData) FetcherOption {
	return func(c *FetcherConfig) {
		c.FeedDataBuffer = feedDataBuffer
	}
}

type DexFetcherOption func(*DexFetcherConfig)

func WithFeeds(feeds []Feed) DexFetcherOption {
	return func(c *DexFetcherConfig) {
		c.Feeds = feeds
	}
}

func WithWebsocketChainReader(websocketChainReader *websocketchainreader.ChainReader) DexFetcherOption {
	return func(c *DexFetcherConfig) {
		c.WebsocketChainReader = websocketChainReader
	}
}

func WithDexFeedDataBuffer(feedDataBuffer chan *FeedData) DexFetcherOption {
	return func(c *DexFetcherConfig) {
		c.FeedDataBuffer = feedDataBuffer
	}
}

type Fetcher struct {
	FeedMap        map[string][]int32
	Ws             *wss.WebsocketHelper
	FeedDataBuffer chan *FeedData
	VolumeCacheMap VolumeCacheMap
	// ProxyPool for the fetcher's REST calls (e.g. volume): its current proxy,
	// the same one the websocket uses; nil = direct.
	ProxyPool *proxypool.Pool
}

type DexFetcher struct {
	Feeds                []Feed
	WebsocketChainReader *websocketchainreader.ChainReader
	FeedDataBuffer       chan *FeedData
	LatestEntries        map[int32]*FeedData
	sync.Mutex
}

type FetcherInterface interface {
	Run(context.Context)
}

type VolumeCache struct {
	UpdatedAt time.Time
	Volume    float64
}

type VolumeCacheMap struct {
	Map   map[int32]VolumeCache
	Mutex sync.Mutex
}

func (vc *VolumeCacheMap) Get(key int32) (VolumeCache, bool) {
	vc.Mutex.Lock()
	defer vc.Mutex.Unlock()

	cache, ok := vc.Map[key]
	return cache, ok
}

func (vc *VolumeCacheMap) Set(key int32, value VolumeCache) {
	vc.Mutex.Lock()
	defer vc.Mutex.Unlock()
	if vc.Map == nil {
		vc.Map = make(map[int32]VolumeCache)
	}

	vc.Map[key] = value
}

// FreshVolume returns the cached volume of key if it was updated within
// VolumeCacheLifespan.
func (vc *VolumeCacheMap) FreshVolume(key int32) (float64, bool) {
	cache, ok := vc.Get(key)
	if !ok || cache.UpdatedAt.Before(time.Now().Add(-VolumeCacheLifespan)) {
		return 0, false
	}
	return cache.Volume, true
}

func capitalizeFirstLetter(s string) string {
	if len(s) == 0 {
		return s
	}

	// Convert string to a slice of runes
	runes := []rune(s)

	// Capitalize the first rune
	runes[0] = unicode.ToUpper(runes[0])

	// Convert back to string
	return string(runes)
}
