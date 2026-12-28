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

	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/websocketfetcher"
)

const (
	updatePollInterval = 50 * time.Millisecond
	// multiplierMaxAge is how old the value of a multiplier pair may be for a pair
	// that needs it to switch.
	multiplierMaxAge = time.Minute
)

// newHTTPFeedSlack is how much longer than its fetch interval a new HTTP source
// gets for its first value. A variable for tests.
var newHTTPFeedSlack = FetcherRequestTimeout

// pendingPair is a pair that switches to its new config once that has data.
type pendingPair struct {
	config   nodeconfig.ConfigFeeds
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

	// nobody reads these feeds yet: a value left from an earlier time they were
	// configured must not pass for a new one
	a.LatestFeedDataMap.Mu.Lock()
	for _, pair := range pending {
		for _, feed := range newFeeds(a.LocalAggregators[pair.config.ID], pair.config.Feeds) {
			delete(a.LatestFeedDataMap.FeedDataMap, feed.ID)
		}
	}
	a.LatestFeedDataMap.Mu.Unlock()

	connections, err := a.WebsocketFetcher.BeginUpdate(ctx, configs)
	if err != nil {
		return "", err
	}
	defer connections.Finish()
	for _, pair := range pending {
		if err := a.startPairFetcher(ctx, pair); err != nil {
			return "", err
		}
		pair.deadline = a.feedsDeadline(pair.config, connections)
	}
	// a multiplier may be one of the other pending pairs
	var last time.Time
	for _, pair := range pending {
		last = later(last, pair.deadline)
	}
	for _, pair := range pending {
		if !a.multipliersReady(pair.config) {
			pair.deadline = last.Add(newHTTPFeedSlack)
		}
	}

	waitCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	a.setInterrupt(interrupt)
	defer a.setInterrupt(nil)
	ticker := time.NewTicker(updatePollInterval)
	defer ticker.Stop()
	for {
		interrupted := waitCtx.Err() != nil
		waiting := pending[:0]
		for _, pair := range pending {
			if !interrupted && time.Now().Before(pair.deadline) && !a.pairReady(pair.config) {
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
		if interrupted || len(pending) == 0 && connections.Ready() {
			break
		}
		select {
		case <-waitCtx.Done():
		case <-ticker.C:
		}
	}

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
	a.syncMetrics()

	return updateSummary(added, changed, removed, connections.Changed(), len(configs)), nil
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
		if err := a.startFetcher(ctx, fetcher); err != nil {
			return err
		}
		fetchers[config.ID] = fetcher
		// spread the requests of many changed pairs, as startAllFetchers
		time.Sleep(time.Millisecond * time.Duration(rand.Intn(100)+50))
	}
	pair.previous = old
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
// data.
func (a *App) pairReady(config nodeconfig.ConfigFeeds) bool {
	feeds := newFeeds(a.LocalAggregators[config.ID], config.Feeds)
	a.LatestFeedDataMap.Mu.RLock()
	missing := slices.ContainsFunc(feeds, func(feed Feed) bool {
		return a.LatestFeedDataMap.FeedDataMap[feed.ID] == nil
	})
	a.LatestFeedDataMap.Mu.RUnlock()
	return !missing && a.multipliersReady(config)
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

// feedsDeadline is when the new feeds of config should have data at the latest.
func (a *App) feedsDeadline(config nodeconfig.ConfigFeeds, connections *websocketfetcher.Update) time.Time {
	deadline := time.Now()
	for _, feed := range newFeeds(a.LocalAggregators[config.ID], config.Feeds) {
		if _, typed := nodeconfig.FeedType(feed); typed {
			return later(deadline, connections.Deadline())
		}
		deadline = later(deadline, time.Now().Add(time.Duration(config.FetchInterval)*time.Millisecond+newHTTPFeedSlack))
	}
	return deadline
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

// interruptUpdate ends the wait of a running update, which then switches the
// remaining pairs at once. It reports whether there was such a wait.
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
