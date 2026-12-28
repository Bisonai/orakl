package websocketfetcher

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/utils/proxyenv"
	"bisonai.com/orakl/node/pkg/utils/proxypool"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/rs/zerolog/log"
)

// takeoverLiveAge is how recent a feed's trade (or book) must be for a takeover
// to wait for it: a source that was already silent can't hold one up.
const takeoverLiveAge = time.Minute

// Bound of the wait for a replacement to deliver every live feed it takes over:
// takeoverTimeout plus takeoverTimeoutPerFeed for each of its feeds. Several
// exchanges get one subscription per feed, a second apart, and are read only
// after the last one (wss); a DEX fetcher starts its feeds a second apart too.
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
// Update can replace it without touching the others.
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

// takeoverNeed is the live data that the previous connection supplies for a feed.
type takeoverNeed struct {
	trade, volume, book bool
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
// closes covered once every feed in waiting was delivered in full.
type takeoverTap struct {
	in       chan *common.FeedData
	out      chan<- *common.FeedData
	waiting  map[int32]takeoverNeed // owned by run once started
	covered  chan struct{}
	released chan struct{} // closed when the previous connection is given up
}

func (t *takeoverTap) run(ctx context.Context) {
	covered, released := false, t.released
	for {
		if !covered && len(t.waiting) == 0 {
			covered = true
			close(t.covered)
		}
		select {
		case <-ctx.Done():
			return
		case <-released:
			released = nil
			clear(t.waiting)
		case fd := <-t.in:
			if need, ok := t.waiting[fd.FeedID]; ok {
				if need.lacks(fd) {
					continue
				}
				if need.metBy(fd) {
					delete(t.waiting, fd.FeedID)
				}
			}
			if !common.SendFeedData(ctx, t.out, fd) {
				return
			}
		}
	}
}

// Update applies the config store's current feeds to the running App. It
// replaces only the providers whose feeds changed and returns their names,
// sorted. A replacement starts before its predecessor stops, so the unchanged
// feeds of that provider keep updating; all other connections, and the chain
// reader with its RPC connections, stay as they are. On error nothing changed.
//
// The App must be running, and Update must not overlap Start, Stop or another
// Update.
func (a *App) Update(ctx context.Context) ([]string, error) {
	wanted := make(map[providerKey][]common.Feed)
	for name, feeds := range a.config.cexFeeds() {
		wanted[providerKey{name: name}] = feeds
	}
	for name, feeds := range a.config.dexFeeds() {
		wanted[providerKey{name: name, dex: true}] = feeds
	}

	// build every replacement before starting any
	var replacements []*provider
	for key, feeds := range wanted {
		old := a.providers[key]
		if old != nil && EqualFeeds(old.feeds, feeds) {
			continue
		}
		if len(feeds) == 0 {
			continue // stopped below
		}

		tap := &takeoverTap{
			in:       make(chan *common.FeedData, a.config.BufferSize),
			out:      a.buffer,
			waiting:  a.liveFeeds(old, feeds),
			covered:  make(chan struct{}),
			released: make(chan struct{}),
		}
		var p *provider
		if key.dex {
			p = a.newDexProvider(a.config, key.name, feeds, tap.in)
		} else {
			var err error
			if p, err = a.newCexProvider(ctx, a.config, key.name, feeds, tap.in); err != nil {
				return nil, err
			}
		}
		p.tap = tap
		replacements = append(replacements, p)
	}

	var changed []string
	for key, old := range a.providers {
		if len(wanted[key]) == 0 && len(old.feeds) > 0 {
			old.stop()
			delete(a.providers, key)
			changed = append(changed, key.name)
		}
	}

	var wg sync.WaitGroup
	for _, p := range replacements {
		old := a.providers[p.key]
		a.setProvider(p)
		changed = append(changed, p.key.name)
		p.start(a.runCtx)
		if old == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.awaitTakeover(a.runCtx)
			old.stop()
			close(p.tap.released)
		}()
	}
	wg.Wait()

	if a.chainReader != nil {
		a.chainReader.RetainMetrics(a.chainIds())
	}
	slices.Sort(changed)
	return changed, nil
}

// awaitTakeover returns once p delivers every live feed it takes over, or
// after the takeover timeout.
func (p *provider) awaitTakeover(ctx context.Context) {
	timeout := takeoverTimeout + time.Duration(len(p.feeds))*takeoverTimeoutPerFeed
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.tap.covered:
	case <-ctx.Done():
	case <-timer.C:
		// expected when a thinly traded pair had no trade meanwhile
		log.Info().Str("Player", "WebsocketFetcher").Str("provider", p.key.name).Dur("timeout", timeout).
			Msg("replacement has not delivered every feed yet, closing the previous connection")
	}
}

// liveFeeds returns the feeds that old has in common with feeds (same ID: same
// definition, see nodeconfig) and that have a recent trade or book, with what
// their stored data consists of.
func (a *App) liveFeeds(old *provider, feeds []common.Feed) map[int32]takeoverNeed {
	live := make(map[int32]takeoverNeed)
	if old == nil {
		return live
	}
	running := make(map[int32]bool, len(old.feeds))
	for _, feed := range old.feeds {
		running[feed.ID] = true
	}
	since := time.Now().Add(-takeoverLiveAge)
	recent := func(t *time.Time) bool { return t != nil && t.After(since) }
	a.latestFeedDataMap.Mu.RLock()
	defer a.latestFeedDataMap.Mu.RUnlock()
	for _, feed := range feeds {
		data := a.latestFeedDataMap.FeedDataMap[feed.ID]
		if !running[feed.ID] || data == nil {
			continue
		}
		need := takeoverNeed{
			trade:  !data.BookOnly && recent(data.Timestamp),
			volume: !data.BookOnly && data.Volume > 0,
			book:   recent(data.BookTimestamp),
		}
		if need.trade || need.book {
			live[feed.ID] = need
		}
	}
	return live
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
		feeds = c.ConfigStore.FeedsOfType(common.WssFeedType)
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
		feeds[name] = c.ConfigStore.FeedsOfType(common.DexFeedType(name))
	}
	return feeds
}

// EqualFeeds reports whether a and b hold the same feeds in the same order.
func EqualFeeds(a, b []types.Feed) bool {
	return slices.EqualFunc(a, b, equalFeed)
}

func equalFeed(a, b types.Feed) bool {
	return a.ID == b.ID && a.Name == b.Name && a.ConfigID == b.ConfigID && bytes.Equal(a.Definition, b.Definition)
}
