package fetcher

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"time"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/websocketfetcher"
)

const (
	updatePollInterval = 50 * time.Millisecond
	// multiplierMaxAge is how old the value of a multiplier pair may be for a pair
	// that needs it to switch.
	multiplierMaxAge = time.Minute
	// newFeedMaxAge is how old the first value of a new feed may be.
	newFeedMaxAge = time.Minute
)

// newHTTPFeedTimeout is how long a new HTTP source gets for its first value: one
// fetch with its retries. A variable for tests.
var newHTTPFeedTimeout = 20 * time.Second

// pendingPair is a pair that switches to its new config once that has data.
type pendingPair struct {
	config   nodeconfig.ConfigFeeds
	started  bool     // a new fetcher runs next to previous
	previous *Fetcher // to stop after the switch (nil: none)
	deadline time.Time
}

// update applies the config store to the running app, restarting only what
// changed: the pairs whose settings or feeds differ, and the exchange
// connections whose feeds differ (websocketfetcher.App.BeginUpdate). It returns
// a summary for the admin response. A stopped app is refreshed instead, which
// starts it.
//
// A pair switches as soon as everything it reads has data, or its wait is over;
// what it read before runs until then. So it neither falls below its quorum nor
// repeats the last value of a stopped source.
//
// Another command ends the wait (interruptUpdate): pairs that did not switch yet
// then stay on what they read before, which the next update takes on from.
//
// It compares with what is running rather than with the previous config, so
// whatever an earlier failure left out is applied by the next update.
func (a *App) update(ctx context.Context) (string, error) {
	if !a.WebsocketFetcher.Running() {
		if err := a.refresh(ctx); err != nil {
			return "", err
		}
		return "was stopped: full refresh", nil
	}

	configs := a.Configs.ConfigsWithFeeds()
	loaded := make(map[int32]bool, len(configs))
	var added, changed, removed []string

	// Pairs that miss nothing first: dropping a bad source or changing a setting
	// must not depend on new connections.
	var pending []*pendingPair
	for _, config := range configs {
		loaded[config.ID] = true
		old := a.LocalAggregators[config.ID]
		if old != nil && old.Config.Equal(config.Config) && websocketfetcher.EqualFeeds(old.Feeds, config.Feeds) {
			continue
		}
		if old == nil {
			added = append(added, config.Name)
		} else {
			changed = append(changed, config.Name)
		}
		pair := &pendingPair{config: config}
		if len(newFeeds(old, config.Feeds)) > 0 || !a.multipliersReady(config) {
			pending = append(pending, pair)
			continue
		}
		if err := a.startPairFetcher(ctx, pair); err != nil {
			return "", err
		}
		if err := a.switchPair(ctx, pair); err != nil {
			return "", err
		}
	}
	a.syncMetrics()

	connections, err := a.WebsocketFetcher.BeginUpdate(ctx, configs)
	if err != nil {
		return "", err
	}
	for _, pair := range pending {
		if err := a.startPairFetcher(ctx, pair); err != nil {
			a.abandonPairs(ctx, pending)
			return "", err
		}
	}
	a.setDeadlines(pending)

	waitCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	a.setInterrupt(interrupt)
	defer a.setInterrupt(nil)
	ticker := time.NewTicker(updatePollInterval)
	defer ticker.Stop()
	for {
		var waiting []*pendingPair
		for _, pair := range pending {
			if time.Now().Before(pair.deadline) && !a.pairReady(pair.config) {
				waiting = append(waiting, pair)
				continue
			}
			if err := a.switchPair(ctx, pair); err != nil {
				return "", err
			}
		}
		if len(waiting) < len(pending) {
			a.syncMetrics()
		}
		pending = waiting
		if len(pending) == 0 {
			break
		}
		select {
		case <-waitCtx.Done():
			a.abandonPairs(ctx, pending)
			return "", errorSentinel.ErrFetcherUpdateSuperseded
		case <-ticker.C:
		}
	}
	a.setInterrupt(nil)

	// last, as a pair may have needed one as multiplier until it switched
	for id, localAggregator := range a.LocalAggregators {
		if loaded[id] {
			continue
		}
		if err := a.removePair(ctx, localAggregator); err != nil {
			return "", err
		}
		removed = append(removed, localAggregator.Name)
	}
	a.WebsocketFetcher.FinishUpdate()
	a.syncMetrics()

	return updateSummary(added, changed, removed, connections, len(configs)), nil
}

// startPairFetcher starts the fetcher for the pair's new config, unless the
// running one does the same. The previous one runs until switchPair.
func (a *App) startPairFetcher(ctx context.Context, pair *pendingPair) error {
	config := pair.config
	old := a.Fetchers[config.ID]
	if old.matches(config.Config, config.HTTPFeeds) {
		return nil
	}
	fetchers := maps.Clone(a.Fetchers)
	delete(fetchers, config.ID)
	if len(config.HTTPFeeds) > 0 {
		fetcher := NewFetcher(config.Config, config.HTTPFeeds, a.LatestFeedDataMap)
		fetcher.fetchAtStart = true
		if err := a.startFetcher(ctx, fetcher); err != nil {
			return err
		}
		fetchers[config.ID] = fetcher
		// spread the requests of many changed pairs, as startAllFetchers
		time.Sleep(time.Millisecond * time.Duration(rand.Intn(100)+50))
	}
	pair.started, pair.previous = true, old
	a.Fetchers = fetchers
	return nil
}

// switchPair replaces the pair's local aggregator, then stops its previous
// fetcher.
func (a *App) switchPair(ctx context.Context, pair *pendingPair) error {
	config := pair.config
	if old := a.LocalAggregators[config.ID]; old != nil {
		if err := a.stopLocalAggregator(ctx, old); err != nil {
			return err
		}
	}
	localAggregator := NewLocalAggregator(config.Config, config.Feeds, a.Bus, a.LatestFeedDataMap, a.LocalAggregateValueMap)
	if err := a.startLocalAggregator(ctx, localAggregator); err != nil {
		return err
	}
	// a new map, as metrics read the loaded one on scrape (syncMetrics)
	localAggregators := maps.Clone(a.LocalAggregators)
	localAggregators[config.ID] = localAggregator
	a.LocalAggregators = localAggregators
	if pair.previous != nil {
		return a.stopFetcher(ctx, pair.previous)
	}
	return nil
}

// abandonPairs stops the new fetchers of pairs that did not switch; their
// previous ones still run.
func (a *App) abandonPairs(ctx context.Context, pairs []*pendingPair) {
	fetchers := maps.Clone(a.Fetchers)
	for _, pair := range pairs {
		if !pair.started {
			continue
		}
		id := pair.config.ID
		if fetcher := fetchers[id]; fetcher != nil {
			_ = a.stopFetcher(ctx, fetcher) // fails only if never started
		}
		delete(fetchers, id)
		if pair.previous != nil {
			fetchers[id] = pair.previous
		}
	}
	a.Fetchers = fetchers
}

func (a *App) removePair(ctx context.Context, localAggregator *LocalAggregator) error {
	id := localAggregator.ID
	if fetcher := a.Fetchers[id]; fetcher != nil {
		if err := a.stopFetcher(ctx, fetcher); err != nil {
			return err
		}
		fetchers := maps.Clone(a.Fetchers)
		delete(fetchers, id)
		a.Fetchers = fetchers
	}
	if err := a.stopLocalAggregator(ctx, localAggregator); err != nil {
		return err
	}
	localAggregators := maps.Clone(a.LocalAggregators)
	delete(localAggregators, id)
	a.LocalAggregators = localAggregators
	return nil
}

// newFeeds returns the feeds that the running aggregator old (nil: none) does
// not read; a redefined feed has a new ID (nodeconfig).
func newFeeds(old *LocalAggregator, feeds []Feed) []Feed {
	if old == nil {
		return feeds
	}
	return slices.DeleteFunc(slices.Clone(feeds), func(feed Feed) bool {
		return slices.ContainsFunc(old.Feeds, func(known Feed) bool { return known.ID == feed.ID })
	})
}

// pairReady reports whether every new feed and every multiplier of config has
// data that its aggregator can use.
func (a *App) pairReady(config nodeconfig.ConfigFeeds) bool {
	now := time.Now()
	feeds := newFeeds(a.LocalAggregators[config.ID], config.Feeds)
	a.LatestFeedDataMap.Mu.RLock()
	missing := slices.ContainsFunc(feeds, func(feed Feed) bool {
		data := a.LatestFeedDataMap.FeedDataMap[feed.ID]
		return data == nil || !hasPrice(data, config.Config, now)
	})
	a.LatestFeedDataMap.Mu.RUnlock()
	return !missing && a.multipliersReady(config)
}

// hasPrice reports whether data is recent and has a price for config: only pairs
// priced by book mid can use a book without a trade. A value left from an earlier
// time the feed was configured is not recent.
func hasPrice(data *FeedData, config Config, now time.Time) bool {
	if config.PriceSource == PriceSourceMid {
		if _, ok := midPrice(data, now); ok {
			return true
		}
	}
	return !data.BookOnly && data.Timestamp != nil && now.Sub(*data.Timestamp) < newFeedMaxAge
}

func (a *App) multipliersReady(config nodeconfig.ConfigFeeds) bool {
	names := []*string{config.MultiplyBy}
	for _, feed := range config.Feeds {
		var definition struct {
			MultiplyBy *string `json:"multiplyBy"`
		}
		if json.Unmarshal(feed.Definition, &definition) == nil {
			names = append(names, definition.MultiplyBy)
		}
	}
	return !slices.ContainsFunc(names, func(name *string) bool {
		if name == nil || *name == "" {
			return false
		}
		value, ok := a.LocalAggregateValueMap.Get(*name)
		return !ok || time.Since(value.Timestamp) > multiplierMaxAge
	})
}

// setDeadlines sets when each pair switches at the latest: the time its new
// sources need, plus that of a multiplier that may be another of the pairs.
func (a *App) setDeadlines(pairs []*pendingPair) {
	now := time.Now()
	last := now
	for _, pair := range pairs {
		pair.deadline = now
		for _, feed := range newFeeds(a.LocalAggregators[pair.config.ID], pair.config.Feeds) {
			if _, typed := nodeconfig.FeedType(feed); typed {
				pair.deadline = later(pair.deadline, a.WebsocketFetcher.Deadline())
			} else {
				pair.deadline = later(pair.deadline, now.Add(newHTTPFeedTimeout))
			}
		}
		last = later(last, pair.deadline)
	}
	for _, pair := range pairs {
		if !a.multipliersReady(pair.config) {
			pair.deadline = last.Add(newHTTPFeedTimeout)
		}
	}
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (a *App) setInterrupt(interrupt context.CancelFunc) {
	a.interruptMu.Lock()
	defer a.interruptMu.Unlock()
	a.interrupt = interrupt
}

// interruptUpdate ends the wait of a running update, see update. It reports whether there was such a wait.
func (a *App) interruptUpdate() bool {
	a.interruptMu.Lock()
	defer a.interruptMu.Unlock()
	if a.interrupt == nil {
		return false
	}
	a.interrupt()
	return true
}

// matches reports whether the running fetcher f (nil: none) already does what
// config needs; it uses only the fetch interval and the HTTP feeds.
func (f *Fetcher) matches(config Config, httpFeeds []Feed) bool {
	if f == nil {
		return len(httpFeeds) == 0
	}
	return f.FetchInterval == config.FetchInterval && websocketfetcher.EqualFeeds(f.Feeds, httpFeeds)
}

func updateSummary(added, changed, removed, connections []string, total int) string {
	var parts []string
	for _, group := range []struct {
		label string
		names []string
	}{
		{"added", added}, {"changed", changed}, {"removed", removed}, {"reconnected", connections},
	} {
		if len(group.names) == 0 {
			continue
		}
		slices.Sort(group.names)
		parts = append(parts, fmt.Sprintf("%s: %s", group.label, strings.Join(group.names, ", ")))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("no changes, %d pairs kept", total)
	}
	parts = append(parts, fmt.Sprintf("kept: %d of %d pairs", total-len(added)-len(changed), total))
	return strings.Join(parts, "; ")
}
