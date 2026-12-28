package websocketfetcher

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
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

// takeoverTimeoutMax keeps an update, which waits for the new feeds of these
// connections, below the default timeout of the admin CLI.
const takeoverTimeoutMax = 4 * time.Minute

// Bound of the wait for a replacement to deliver every live feed it takes over:
// takeoverTimeout plus takeoverTimeoutPerFeed for each of its feeds. Several
// exchanges get one subscription per feed, a second apart, and are read only
// after the last one (wss; bitstamp two, for its few feeds); a DEX fetcher starts its feeds a second apart too.
// Variables for tests.
var (
	takeoverTimeout        = 30 * time.Second
	takeoverTimeoutPerFeed = time.Second
	// takeoverGrace is for a replacement that delivers its first data only after
	// the timeout.
	takeoverGrace = 10 * time.Second
)

type providerKey struct {
	name string
	dex  bool
}

// provider is one exchange (or DEX) with its own connection and lifetime, so
// an update can replace it without touching the others.
type provider struct {
	key     providerKey
	feeds   []common.Feed
	fetcher common.FetcherInterface
	ctx     context.Context // of the current run
	cancel  context.CancelFunc
	started time.Time
	// tap, if set, receives the fetcher's data before the App's buffer does
	tap *takeoverTap
}

func (p *provider) start(ctx context.Context) {
	p.ctx, p.cancel = context.WithCancel(ctx)
	p.started = time.Now()
	if p.tap != nil {
		go p.tap.run(p.ctx)
	}
	go p.fetcher.Run(p.ctx)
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
	needs    map[int32]takeoverNeed // owned by run
	first    chan struct{}          // closed on the first data
	covered  chan struct{}
	released chan struct{} // closed when the previous connection is stopped
}

func newTakeoverTap(size int, out chan<- *common.FeedData, needs map[int32]takeoverNeed) *takeoverTap {
	return &takeoverTap{
		in:       make(chan *common.FeedData, size),
		out:      out,
		needs:    needs,
		first:    make(chan struct{}),
		covered:  make(chan struct{}),
		released: make(chan struct{}),
	}
}

// forwardOnly is t for a restarted App: there is no previous connection any more.
func (t *takeoverTap) forwardOnly() *takeoverTap {
	next := newTakeoverTap(0, t.out, nil)
	next.in = t.in // the fetcher's buffer
	return next
}

func (t *takeoverTap) run(ctx context.Context) {
	needs, released := t.needs, t.released
	waiting := 0
	for _, need := range needs {
		if need.live {
			waiting++
		}
	}
	delivered, covered := false, false
	for {
		if waiting == 0 && !covered {
			covered = true
			close(t.covered)
		}
		select {
		case <-ctx.Done():
			return
		case <-released:
			needs, released, waiting = nil, nil, 0
		case fd := <-t.in:
			if !delivered {
				delivered = true
				close(t.first)
			}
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

// handover is the previous connections of a provider that still run (several
// after unfinished updates, latest last), and their replacement (nil: the provider
// was removed).
type handover struct {
	old  []*provider
	next *provider
}

// previousOf returns p and the connections it has not taken over from yet.
func (a *App) previousOf(p *provider) []*provider {
	for _, h := range a.handovers {
		if h.next == p {
			return append(slices.Clone(h.old), p)
		}
	}
	return []*provider{p}
}

// Supplied returns the IDs of the feeds that running connections deliver.
func (a *App) Supplied() map[int32]bool {
	running := slices.Collect(maps.Values(a.providers))
	for _, h := range a.handovers {
		running = append(running, h.old...)
	}
	ids := make(map[int32]bool)
	for _, p := range running {
		for _, feed := range p.feeds {
			ids[feed.ID] = true
		}
	}
	return ids
}

// handOver begins the hand-over from p, and from all p has not taken over from
// yet, to next (nil: none).
func (a *App) handOver(p, next *provider) {
	h := handover{old: a.previousOf(p), next: next}
	a.handovers = slices.DeleteFunc(a.handovers, func(h handover) bool { return h.next == p })
	a.handovers = append(a.handovers, h)
}

// BeginUpdate applies the feeds of configs to the running App: it starts a
// replacement for each provider whose feeds changed and returns the names of all
// that changed, sorted. The previous connections, also those of removed
// providers, keep running at least until FinishUpdate, so that the caller can
// first switch everything that reads a changed feed. All other connections, and
// the chain reader with its RPC connections, stay as they are. On error nothing
// changed.
//
// Without FinishUpdate, the previous connections stay for the next update to
// finish. The App must be running, and the update methods must not overlap each
// other, Start or Stop.
func (a *App) BeginUpdate(ctx context.Context, configs []nodeconfig.ConfigFeeds) ([]string, error) {
	appConfig := a.config
	appConfig.feedsByType = feedsByType(configs)
	wanted := make(map[providerKey][]common.Feed)
	for name, feeds := range appConfig.cexFeeds() {
		wanted[providerKey{name: name}] = feeds
	}
	for name, feeds := range appConfig.dexFeeds() {
		wanted[providerKey{name: name, dex: true}] = feeds
	}

	// a provider removed by an unfinished update and wanted again still runs
	for i, h := range a.handovers {
		latest := h.old[len(h.old)-1]
		if h.next == nil && len(wanted[latest.key]) > 0 && a.providers[latest.key] == nil {
			a.setProvider(latest)
			a.handovers[i] = handover{old: h.old[:len(h.old)-1], next: latest}
		}
	}
	a.handovers = slices.DeleteFunc(a.handovers, func(h handover) bool { return len(h.old) == 0 })

	// build every replacement before starting any
	var replacements []*provider
	for key, feeds := range wanted {
		old := a.providers[key]
		if len(feeds) == 0 || old != nil && EqualFeeds(old.feeds, feeds) {
			continue
		}
		var previous []*provider
		if old != nil {
			previous = a.previousOf(old)
		}
		tap := newTakeoverTap(appConfig.BufferSize, a.buffer, a.takeoverNeeds(previous, feeds))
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
		replacements = append(replacements, p)
	}

	a.config = appConfig
	var changed []string
	for key, old := range a.providers {
		if len(wanted[key]) == 0 && len(old.feeds) > 0 {
			a.handOver(old, nil)
			changed = append(changed, key.name)
			delete(a.providers, key)
		}
	}
	for _, p := range replacements {
		if old := a.providers[p.key]; old != nil {
			a.handOver(old, p)
		}
		changed = append(changed, p.key.name)
		a.setProvider(p)
		p.start(a.runCtx)
	}
	slices.Sort(changed)
	return changed, nil
}

// Deadline is when every connection should deliver all its feeds at the latest.
func (a *App) Deadline() time.Time {
	var deadline time.Time
	for _, p := range a.providers {
		if d := p.deadline(); d.After(deadline) {
			deadline = d
		}
	}
	return deadline
}

func (p *provider) deadline() time.Time {
	return p.started.Add(min(takeoverTimeout+time.Duration(len(p.feeds))*takeoverTimeoutPerFeed, takeoverTimeoutMax))
}

// FinishUpdate lets go of the previous connections. That of a removed provider
// stops now, any other one in the background once its replacement took over.
func (a *App) FinishUpdate() {
	chains := a.chainIds()
	a.usedChains.Store(&chains)
	reader := a.chainReader
	retainChains := func() {
		if reader != nil {
			reader.RetainMetrics(*a.usedChains.Load())
		}
	}
	for _, h := range a.handovers {
		stopOld := func() {
			for _, old := range h.old {
				old.stop()
			}
		}
		if h.next == nil {
			stopOld()
			continue
		}
		tap, deadline := h.next.tap, h.next.deadline()
		ctx, name := h.next.ctx, h.next.key.name
		go func() {
			tap.awaitTakeover(ctx, name, deadline)
			stopOld()
			close(tap.released)
			retainChains()
		}()
	}
	a.handovers = nil
	retainChains()
}

// awaitTakeover returns once the replacement delivers every live feed it takes
// over, or at the deadline. A replacement without any data by then doesn't work
// (yet), so it waits on: the previous connection may be the only working one.
func (t *takeoverTap) awaitTakeover(ctx context.Context, name string, deadline time.Time) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-t.covered:
		return
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	select {
	case <-t.first:
		// expected when a thinly traded pair had no trade meanwhile
		log.Info().Str("Player", "WebsocketFetcher").Str("provider", name).
			Msg("new connection has not delivered every feed yet, closing the previous one")
		return
	default:
	}
	log.Warn().Str("Player", "WebsocketFetcher").Str("provider", name).
		Msg("new connection has not delivered anything, keeping the previous one until it does")
	select {
	case <-t.first:
	case <-ctx.Done():
		return
	}
	grace := time.NewTimer(takeoverGrace)
	defer grace.Stop()
	select {
	case <-t.covered:
	case <-ctx.Done():
	case <-grace.C:
	}
}

// takeoverNeeds returns what the running connections previous supply for the feeds
// they have in common with feeds (same ID: same definition, see nodeconfig).
func (a *App) takeoverNeeds(previous []*provider, feeds []common.Feed) map[int32]takeoverNeed {
	needs := make(map[int32]takeoverNeed)
	running := make(map[int32]bool)
	for _, p := range previous {
		for _, feed := range p.feeds {
			running[feed.ID] = true
		}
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
