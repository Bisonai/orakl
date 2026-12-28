package websocketfetcher

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"bisonai.com/orakl/node/pkg/chain/websocketchainreader"
	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/secrets"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/aerodrome"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/binance"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/bingx"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/bitget"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/bithumb"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/bitmart"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/bitstamp"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/btse"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/bybit"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/capybara"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/coinbase"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/coinone"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/crypto"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/gateio"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/gemini"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/gopax"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/hashkey"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/huobi"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/korbit"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/kraken"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/kucoin"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/lbank"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/mexc"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/okx"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/orangex"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/pancakeswap"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/uniswap"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/uniswapv4"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/upbit"
	"bisonai.com/orakl/node/pkg/websocketfetcher/providers/xt"
	"github.com/rs/zerolog/log"
)

const (
	DefaultStoreInterval = 100 * time.Millisecond
	DefaultBufferSize    = 6000
)

type AppConfig struct {
	// SetFromConfig loads CEX (wss) feeds from ConfigStore; DEX feeds always
	// come from ConfigStore.
	SetFromConfig bool
	ConfigStore   *nodeconfig.Store
	// feedsByType, if set, is used instead of ConfigStore (WithConfigs)
	feedsByType       map[string][]common.Feed
	Feeds             []common.Feed
	CexFactories      map[string]func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error)
	DexFactories      map[string]func(...common.DexFetcherOption) common.FetcherInterface
	BufferSize        int
	StoreInterval     time.Duration
	LatestFeedDataMap *types.LatestFeedDataMap
}

type AppOption func(*AppConfig)

func WithSetFromConfig(fromConfig bool) AppOption {
	return func(c *AppConfig) {
		c.SetFromConfig = fromConfig
	}
}

func WithConfigStore(store *nodeconfig.Store) AppOption {
	return func(c *AppConfig) {
		c.ConfigStore = store
	}
}

// WithConfigs takes the feeds from configs instead of the config store, which a
// config sync may change meanwhile.
func WithConfigs(configs []nodeconfig.ConfigFeeds) AppOption {
	return func(c *AppConfig) {
		c.feedsByType = feedsByType(configs)
	}
}

func WithFeeds(feeds []common.Feed) AppOption {
	return func(c *AppConfig) {
		c.Feeds = feeds
	}
}

func WithCexFactories(factories map[string]func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error)) AppOption {
	return func(c *AppConfig) {
		c.CexFactories = factories
	}
}

func WithBufferSize(size int) AppOption {
	return func(c *AppConfig) {
		c.BufferSize = size
	}
}

func WithStoreInterval(interval time.Duration) AppOption {
	return func(c *AppConfig) {
		c.StoreInterval = interval
	}
}

func WithLatestFeedDataMap(latestFeedDataMap *types.LatestFeedDataMap) AppOption {
	return func(c *AppConfig) {
		c.LatestFeedDataMap = latestFeedDataMap
	}
}

type App struct {
	// usedChains are the chain IDs of the DEX feeds in use since the last update
	usedChains atomic.Pointer[[]string]

	providers         map[providerKey]*provider
	handovers         []handover // begun by BeginUpdate, for FinishUpdate
	unfinished        bool       // stopped with handovers left, see Unfinished
	config            AppConfig  // of the last Init or update
	buffer            chan *common.FeedData
	storeInterval     time.Duration
	chainReader       *websocketchainreader.ChainReader
	latestFeedDataMap *types.LatestFeedDataMap
	// runCtx is the context of the current run (Start to Stop); providers
	// started later by BeginUpdate run on it too.
	runCtx context.Context
	cancel context.CancelFunc
}

func New() *App {
	// default interval so Start on an un-Init'd App doesn't panic in NewTicker
	return &App{storeInterval: DefaultStoreInterval}
}

func (a *App) Init(ctx context.Context, opts ...AppOption) error {
	// fetcher refresh Inits a fresh App; if an App is ever re-Init'd, drop the
	// previous fetchers and chain reader so Start doesn't run stale fetchers
	// writing into an undrained old buffer.
	a.reset()

	cexFactories := map[string]func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error){
		"binance":  binance.New,
		"coinbase": coinbase.New,
		"coinone":  coinone.New,
		"korbit":   korbit.New,
		"kucoin":   kucoin.New,
		"bybit":    bybit.New,
		"upbit":    upbit.New,
		"crypto":   crypto.New,
		"btse":     btse.New,
		"bithumb":  bithumb.New,
		"gateio":   gateio.New,
		"huobi":    huobi.New,
		"mexc":     mexc.New,
		"bitstamp": bitstamp.New,
		"gemini":   gemini.New,
		"lbank":    lbank.New,
		"bitget":   bitget.New,
		"okx":      okx.New,
		"kraken":   kraken.New,
		"bingx":    bingx.New,
		"bitmart":  bitmart.New,
		"xt":       xt.New,
		"gopax":    gopax.New,
		"orangex":  orangex.New,
		"hashkey":  hashkey.New,
	}

	dexFactories := map[string]func(...common.DexFetcherOption) common.FetcherInterface{
		"uniswap":     uniswap.New,
		"capybara":    capybara.New,
		"pancakeswap": pancakeswap.New,
		"uniswapv4":   uniswapv4.New,
		"aerodrome":   aerodrome.New,
	}

	appConfig := &AppConfig{
		SetFromConfig: true,
		ConfigStore:   nodeconfig.Default(),
		CexFactories:  cexFactories,
		DexFactories:  dexFactories,
		BufferSize:    DefaultBufferSize,
		StoreInterval: DefaultStoreInterval,
		LatestFeedDataMap: &types.LatestFeedDataMap{
			FeedDataMap: make(map[int32]*types.FeedData),
			Mu:          sync.RWMutex{},
		},
	}

	for _, opt := range opts {
		opt(appConfig)
	}

	a.latestFeedDataMap = appConfig.LatestFeedDataMap
	a.config = *appConfig

	if err := a.initializeCex(ctx, *appConfig); err != nil {
		return err
	}

	if err := a.initializeDex(ctx, *appConfig); err != nil {
		return err
	}

	return nil
}

func (a *App) reset() {
	a.providers = nil
	if a.chainReader != nil {
		a.chainReader.Close()
		a.chainReader = nil
	}
}

func (a *App) initializeCex(ctx context.Context, appConfig AppConfig) error {
	a.buffer = make(chan *common.FeedData, appConfig.BufferSize)
	a.storeInterval = appConfig.StoreInterval

	feeds := appConfig.cexFeeds()
	for name := range appConfig.CexFactories {
		if _, ok := feeds[name]; !ok {
			log.Warn().Msgf("no feeds for %s", name)
		}
	}
	for name, providerFeeds := range feeds {
		p, err := a.newCexProvider(ctx, appConfig, name, providerFeeds, a.buffer)
		if err != nil {
			return err
		}
		a.setProvider(p)
	}
	return nil
}

func (a *App) initializeDex(ctx context.Context, appConfig AppConfig) error {
	kaiaWebsocketUrl := secrets.GetSecret("KAIA_WEBSOCKET_URL")
	ethWebsocketUrl := secrets.GetSecret("ETH_WEBSOCKET_URL")
	bscWebsocketUrl := secrets.GetSecret("BSC_WEBSOCKET_URL")
	polygonWebsocketUrl := secrets.GetSecret("POLYGON_WEBSOCKET_URL")
	// Base / Arbitrum WSS are optional; only nodes that need DEX feeds on
	// those chains set them.  Missing URLs simply skip the dial and the
	// chain won't appear in ChainIdToChainType, so feeds targeting them
	// will fail their per-feed lookup (logged and skipped).  An unreachable
	// endpoint of any chain doesn't fail the others and is redialed on use.
	baseWebsocketUrl := secrets.GetSecret("BASE_WEBSOCKET_URL")
	arbitrumWebsocketUrl := secrets.GetSecret("ARBITRUM_WEBSOCKET_URL")
	if kaiaWebsocketUrl == "" || ethWebsocketUrl == "" || bscWebsocketUrl == "" || polygonWebsocketUrl == "" {
		log.Error().Msg("KAIA_WEBSOCKET_URL, ETH_WEBSOCKET_URL, BSC_WEBSOCKET_URL, and POLYGON_WEBSOCKET_URL must be set")
		return errors.New("KAIA_WEBSOCKET_URL, ETH_WEBSOCKET_URL, BSC_WEBSOCKET_URL, and POLYGON_WEBSOCKET_URL must be set")
	}

	chainReader, err := websocketchainreader.New(
		websocketchainreader.WithEthWebsocketUrl(ethWebsocketUrl),
		websocketchainreader.WithKaiaWebsocketUrl(kaiaWebsocketUrl),
		websocketchainreader.WithBSCWebsocketUrl(bscWebsocketUrl),
		websocketchainreader.WithPolygonWebsocketUrl(polygonWebsocketUrl),
		websocketchainreader.WithBaseWebsocketUrl(baseWebsocketUrl),
		websocketchainreader.WithArbitrumWebsocketUrl(arbitrumWebsocketUrl),
	)
	if err != nil {
		log.Error().Err(err).Msg("error in creating chain reader")
		return err
	}
	a.chainReader = chainReader

	for name, feeds := range appConfig.dexFeeds() {
		a.setProvider(a.newDexProvider(appConfig, name, feeds, a.buffer))
	}

	return nil
}

// Start is non-blocking: cancel is set before it returns so a following Stop
// always cancels this run.
func (a *App) Start(ctx context.Context) {
	if a.cancel != nil {
		log.Debug().Str("Player", "WebsocketFetcher").Msg("websocket fetcher already running")
		return
	}
	ctxWithCancel, cancel := context.WithCancel(ctx)
	a.runCtx = ctxWithCancel
	a.cancel = cancel

	// only now, not in Init: a built App may be discarded (failed refresh)
	if a.chainReader != nil {
		a.chainReader.ActivateMetrics()
	}

	for _, p := range a.providers {
		if p.tap != nil {
			p.tap = p.tap.forwardOnly()
		}
		p.start(ctxWithCancel)
	}

	ticker := time.NewTicker(a.storeInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctxWithCancel.Done():
				return
			case <-ticker.C:
				go a.storeFeedData(ctxWithCancel)
			}
		}
	}()
}

func (a *App) Stop() {
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
		a.runCtx = nil
		a.unfinished = a.unfinished || len(a.handovers) > 0
		a.handovers = nil // all stopped
	}
}

// Unfinished reports whether the App was stopped between BeginUpdate and
// FinishUpdate. Starting it again would not start the previous connections, which
// may still be read: rebuild it instead.
func (a *App) Unfinished() bool {
	return a.unfinished
}

// Running reports whether the App is started.
func (a *App) Running() bool {
	return a.cancel != nil
}

// Close stops the App and releases its chain reader; for discarding an App
// replaced by (or left half-built by) a fetcher refresh.
func (a *App) Close() {
	a.Stop()
	a.reset()
}

func (a *App) storeFeedData(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case feedData := <-a.buffer:
		batch := []*common.FeedData{feedData}
		// Continue to drain the buffer until it's empty
	loop:
		for {
			select {
			case feedData := <-a.buffer:
				batch = append(batch, feedData)
			default:
				break loop
			}
		}

		err := a.latestFeedDataMap.SetLatestFeedData(batch)
		if err != nil {
			log.Error().Err(err).Msg("error in setting latest feed data")
		}
	default:
		return
	}
}
