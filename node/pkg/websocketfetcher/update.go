package websocketfetcher

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/utils/proxyenv"
	"bisonai.com/orakl/node/pkg/utils/proxypool"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/rs/zerolog/log"
)

// takeoverLiveAge is how recent a feed's trade (or book) must be for a takeover
// to wait for it: a source that was already silent can't hold one up.
const takeoverLiveAge = time.Minute

// usableBookAge is how long a stored book is used for mid prices, at most
// (fetcher.MidBookMaxAge): that long it must not be replaced by data without one.
const usableBookAge = 5 * time.Minute

// takeoverTimeoutMax keeps an update below the default timeout of the admin CLI.
const takeoverTimeoutMax = 4 * time.Minute

// Bound of the wait for a replacement to deliver every live feed it takes over:
// takeoverTimeout plus takeoverTimeoutPerFeed for each of its feeds. Several
// exchanges get one subscription per feed, a second apart, and are read only
// after the last one (wss; bitstamp two, for its few feeds); a DEX fetcher starts its feeds a second apart too.
// Variables for tests.
var (
	takeoverTimeout        = 30 * time.Second
	takeoverTimeoutPerFeed = time.Second
)

type providerKey struct {
	name string
	dex  bool
}

// provider is one exchange (or DEX) with its own connection and lifetime, so
// BeginUpdate can replace it without touching the others.
type provider struct {
	key     providerKey
	feeds   []common.Feed
	fetcher common.FetcherInterface
	cancel  context.CancelFunc // nil until started
	// tap, if set, receives the fetcher's data before the App's buffer does
	tap *takeoverTap
}

func (p *provider) start(ctx context.Context) {
	ctx, p.cancel = context.WithCancel(ctx)
	if p.tap != nil {
		go p.tap.run(ctx)
	}
	go p.fetcher.Run(ctx)
}

func (p *provider) stop() {
	if p.cancel != nil {
		p.cancel()
	}
}

// takeoverNeed is what the previous connection supplies for a feed.
type takeoverNeed struct {
	trade, volume, book bool
	// live: the hand-over waits for it (takeoverLiveAge)
	live bool
}

// lacks reports whether fd would replace the feed's stored data with less than
// the previous connection supplies: some fetchers get the order book or the
// volume from elsewhere, later than the first trade.
func (n takeoverNeed) lacks(fd *common.FeedData) bool {
	if fd.BookOnly { // only adds a book to the stored trade
		return false
	}
	return n.volume && fd.Volume == 0 || n.book && fd.BookTimestamp == nil
}

// metBy reports whether fd alone supplies what the previous connection does.
func (n takeoverNeed) metBy(fd *common.FeedData) bool {
	return !n.lacks(fd) && !(n.trade && fd.BookOnly) && !(n.book && fd.BookTimestamp == nil)
}

// takeoverTap forwards a replacement's data to the App's buffer. Until released,
// it holds back data poorer than the previous connection's, which still runs. It
// closes covered once every live feed in needs was delivered in full.
type takeoverTap struct {
	in       chan *common.FeedData
	out      chan<- *common.FeedData
	needs    map[int32]takeoverNeed // owned by the first run
	covered  chan struct{}
	released chan struct{} // closed when the previous connection is given up

	// a stopped and restarted App runs the same tap again
	coverOnce sync.Once
}

func (t *takeoverTap) run(ctx context.Context) {
	// After the hand-over it only forwards: needs still belongs to the run that
	// went through it, which may be ending while a restarted App runs this one.
	needs, released := t.needs, t.released
	select {
	case <-released:
		needs, released = nil, nil
	default:
	}
	waiting := 0
	for _, need := range needs {
		if need.live {
			waiting++
		}
	}
	for {
		if waiting == 0 {
			t.coverOnce.Do(func() { close(t.covered) })
		}
		select {
		case <-ctx.Done():
			return
		case <-released:
			released = nil
			needs, waiting = nil, 0
		case fd := <-t.in:
			if need, ok := needs[fd.FeedID]; ok {
				if need.lacks(fd) {
					continue
				}
				if need.metBy(fd) {
					delete(needs, fd.FeedID)
					if need.live {
						waiting--
					}
				}
			}
			if !common.SendFeedData(ctx, t.out, fd) {
				return
			}
		}
	}
}

// Update is a hand-over in progress: replacements run next to the connections
// they replace until Finish.
type Update struct {
	app      *App
	changed  []string
	previous []*provider // to stop
	started  []*provider
	begin    time.Time
}

// BeginUpdate applies the feeds of configs to the running App. It starts a
// replacement for each provider whose feeds changed and returns. The previous
// connections, also those of removed providers, keep running until Finish: the
// caller first switches everything that reads a changed feed, and waits for
// Ready. All other connections, and
// the chain reader with its RPC connections, stay as they are. On error nothing
// changed.
//
// The App must be running, and an update must not overlap Start, Stop or
// another update.
func (a *App) BeginUpdate(ctx context.Context, configs []nodeconfig.ConfigFeeds) (*Update, error) {
	appConfig := a.config
	appConfig.feedsByType = feedsByType(configs)
	wanted := make(map[providerKey][]common.Feed)
	for name, feeds := range appConfig.cexFeeds() {
		wanted[providerKey{name: name}] = feeds
	}
	for name, feeds := range appConfig.dexFeeds() {
		wanted[providerKey{name: name, dex: true}] = feeds
	}

	u := &Update{app: a}
	// build every replacement before starting any
	for key, feeds := range wanted {
		old := a.providers[key]
		if len(feeds) == 0 || old != nil && EqualFeeds(old.feeds, feeds) {
			continue
		}
		tap := &takeoverTap{
			in:       make(chan *common.FeedData, appConfig.BufferSize),
			out:      a.buffer,
			needs:    a.takeoverNeeds(old, feeds),
			covered:  make(chan struct{}),
			released: make(chan struct{}),
		}
		var p *provider
		if key.dex {
			p = a.newDexProvider(appConfig, key.name, feeds, tap.in)
		} else {
			var err error
			if p, err = a.newCexProvider(ctx, appConfig, key.name, feeds, tap.in); err != nil {
				return nil, err
			}
		}
		p.tap = tap
		u.started = append(u.started, p)
	}

	a.config = appConfig
	for key, old := range a.providers {
		if len(wanted[key]) == 0 && len(old.feeds) > 0 {
			u.previous = append(u.previous, old)
			u.changed = append(u.changed, key.name)
			delete(a.providers, key)
		}
	}
	for _, p := range u.started {
		if old := a.providers[p.key]; old != nil {
			u.previous = append(u.previous, old)
		}
		u.changed = append(u.changed, p.key.name)
		a.setProvider(p)
		p.start(a.runCtx)
	}
	slices.Sort(u.changed)

	u.begin = time.Now()
	return u, nil
}

// Changed lists the providers that were added, replaced or removed.
func (u *Update) Changed() []string {
	return u.changed
}

// Finish stops the previous connections. It must be called once.
func (u *Update) Finish() {
	for _, old := range u.previous {
		old.stop()
	}
	for _, p := range u.started {
		close(p.tap.released)
	}
	if u.app.chainReader != nil {
		u.app.chainReader.RetainMetrics(u.app.chainIds())
	}
}

// Ready reports whether every replacement delivers every live feed it takes over,
// or had its time to.
func (u *Update) Ready() bool {
	for _, p := range u.started {
		select {
		case <-p.tap.covered:
		default:
			// also when a thinly traded pair had no trade meanwhile
			if time.Now().Before(u.begin.Add(p.takeoverTimeout())) {
				return false
			}
		}
	}
	return true
}

// Deadline is when Ready is true at the latest.
func (u *Update) Deadline() time.Time {
	var timeout time.Duration
	for _, p := range u.started {
		timeout = max(timeout, p.takeoverTimeout())
	}
	return u.begin.Add(timeout)
}

func (p *provider) takeoverTimeout() time.Duration {
	return min(takeoverTimeout+time.Duration(len(p.feeds))*takeoverTimeoutPerFeed, takeoverTimeoutMax)
}

// takeoverNeeds returns what old (nil: none) supplies for the feeds it has in
// common with feeds (same ID: same definition, see nodeconfig).
func (a *App) takeoverNeeds(old *provider, feeds []common.Feed) map[int32]takeoverNeed {
	needs := make(map[int32]takeoverNeed)
	if old == nil {
		return needs
	}
	running := make(map[int32]bool, len(old.feeds))
	for _, feed := range old.feeds {
		running[feed.ID] = true
	}
	now := time.Now()
	within := func(t *time.Time, age time.Duration) bool { return t != nil && now.Sub(*t) < age }
	a.latestFeedDataMap.Mu.RLock()
	defer a.latestFeedDataMap.Mu.RUnlock()
	for _, feed := range feeds {
		data := a.latestFeedDataMap.FeedDataMap[feed.ID]
		if !running[feed.ID] || data == nil {
			continue
		}
		need := takeoverNeed{
			trade:  !data.BookOnly && within(data.Timestamp, takeoverLiveAge),
			volume: !data.BookOnly && data.Volume > 0,
			book:   within(data.BookTimestamp, usableBookAge),
		}
		need.live = need.trade || within(data.BookTimestamp, takeoverLiveAge)
		needs[feed.ID] = need
	}
	return needs
}

// chainIds lists the chain IDs of the DEX feeds in use.
func (a *App) chainIds() []string {
	var ids []string
	for key, p := range a.providers {
		if !key.dex {
			continue
		}
		for _, feed := range p.feeds {
			var def common.DexFeedDefinition
			if err := json.Unmarshal(feed.Definition, &def); err != nil {
				continue // its fetcher can't read it either
			}
			ids = append(ids, def.ChainId)
		}
	}
	return ids
}

func (a *App) setProvider(p *provider) {
	if a.providers == nil {
		a.providers = make(map[providerKey]*provider)
	}
	a.providers[p.key] = p
}

func (a *App) newCexProvider(ctx context.Context, appConfig AppConfig, name string, feeds []common.Feed, buffer chan *common.FeedData) (*provider, error) {
	// proxyenv: PROXIES; none = connect directly. Each provider sticks to one
	// proxy and fails over to the next on dial errors (proxypool).
	wsProxies, err := proxyenv.Websocket()
	if err != nil {
		return nil, err
	}
	fetcher, err := appConfig.CexFactories[name](
		ctx,
		common.WithFeedDataBuffer(buffer),
		common.WithFeedMaps(common.GetWssFeedMap(feeds)[name]),
		common.WithProxyPool(proxypool.Get("ws/"+name, wsProxies)),
	)
	if err != nil {
		log.Error().Err(err).Msgf("error in creating %s fetcher", name)
		return nil, err
	}
	return &provider{key: providerKey{name: name}, feeds: feeds, fetcher: fetcher}, nil
}

func (a *App) newDexProvider(appConfig AppConfig, name string, feeds []common.Feed, buffer chan *common.FeedData) *provider {
	fetcher := appConfig.DexFactories[name](
		common.WithFeeds(feeds),
		common.WithDexFeedDataBuffer(buffer),
		common.WithWebsocketChainReader(a.chainReader),
	)
	return &provider{key: providerKey{name: name, dex: true}, feeds: feeds, fetcher: fetcher}
}

// cexFeeds returns the CEX (wss) feeds per provider. Feeds of providers
// without a factory (e.g. removed exchanges still listed in config) are
// skipped, not fatal.
func (c *AppConfig) cexFeeds() map[string][]common.Feed {
	var feeds []common.Feed
	if c.SetFromConfig {
		feeds = c.feedsOfType(common.WssFeedType)
	}
	if len(c.Feeds) > 0 {
		feeds = c.Feeds
	}

	byProvider := make(map[string][]common.Feed)
	for _, feed := range feeds {
		var def common.FeedDefinition
		if err := json.Unmarshal(feed.Definition, &def); err != nil {
			log.Warn().Err(err).Str("feed", feed.Name).Msg("failed to unmarshal definition")
			continue
		}
		name := strings.ToLower(def.Provider)
		byProvider[name] = append(byProvider[name], feed)
	}
	for name := range byProvider {
		if _, ok := c.CexFactories[name]; !ok {
			log.Warn().Str("provider", name).Msg("no websocket fetcher for provider, skipping its feeds")
			delete(byProvider, name)
		}
	}
	return byProvider
}

// dexFeeds returns the feeds of every DEX factory, also those without any.
func (c *AppConfig) dexFeeds() map[string][]common.Feed {
	feeds := make(map[string][]common.Feed, len(c.DexFactories))
	for name := range c.DexFactories {
		feeds[name] = c.feedsOfType(common.DexFeedType(name))
	}
	return feeds
}

func (c *AppConfig) feedsOfType(typ string) []common.Feed {
	if c.feedsByType != nil {
		return c.feedsByType[typ]
	}
	return c.ConfigStore.FeedsOfType(typ)
}

// feedsByType groups the feeds of configs by definition type, ordered by ID as
// the config store does.
func feedsByType(configs []nodeconfig.ConfigFeeds) map[string][]common.Feed {
	byType := make(map[string][]common.Feed)
	for _, config := range configs {
		for _, feed := range config.Feeds {
			if typ, ok := nodeconfig.FeedType(feed); ok {
				byType[typ] = append(byType[typ], feed)
			}
		}
	}
	for _, feeds := range byType {
		slices.SortFunc(feeds, func(a, b common.Feed) int { return int(a.ID - b.ID) })
	}
	return byType
}

// EqualFeeds reports whether a and b, both ordered by ID, are the same feeds. The
// ID tells: a redefined feed has a new one (nodeconfig).
func EqualFeeds(a, b []types.Feed) bool {
	return slices.EqualFunc(a, b, func(a, b types.Feed) bool { return a.ID == b.ID })
}
