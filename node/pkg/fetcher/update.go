package fetcher

import (
	"context"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"time"

	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/websocketfetcher"
)

// httpFeedWaitMax bounds awaitHTTPFeeds; a variable for tests.
var httpFeedWaitMax = 20 * time.Second

// update applies the config store to the running app, restarting only what
// changed: the pairs whose settings or feeds differ, and the exchange
// connections whose feeds differ (websocketfetcher.App.BeginUpdate). It returns a
// summary for the admin response. A stopped app is refreshed instead, which
// starts it.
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

	// replaced, never modified: metrics read them on scrape (syncMetrics)
	fetchers := maps.Clone(a.Fetchers)
	localAggregators := maps.Clone(a.LocalAggregators)
	defer func() {
		a.Fetchers = fetchers
		a.LocalAggregators = localAggregators
		a.syncMetrics()
	}()

	var added, changed, removed []string
	// startNewFetcher returns the fetcher that the switch replaces (nil: none)
	startNewFetcher := func(config nodeconfig.ConfigFeeds) (*Fetcher, error) {
		old := fetchers[config.ID]
		if old.matches(config.Config, config.HTTPFeeds) {
			return nil, nil
		}
		delete(fetchers, config.ID)
		if len(config.HTTPFeeds) > 0 {
			fetcher := NewFetcher(config.Config, config.HTTPFeeds, a.LatestFeedDataMap)
			if err := a.startFetcher(ctx, fetcher); err != nil {
				return old, err
			}
			fetchers[config.ID] = fetcher
			// spread the requests of many changed pairs, as startAllFetchers
			time.Sleep(time.Millisecond * time.Duration(rand.Intn(100)+50))
		}
		return old, nil
	}
	switchAggregator := func(config nodeconfig.ConfigFeeds) error {
		old := localAggregators[config.ID]
		if old != nil && old.Config.Equal(config.Config) && websocketfetcher.EqualFeeds(old.Feeds, config.Feeds) {
			return nil
		}
		if old == nil {
			added = append(added, config.Name)
		} else {
			changed = append(changed, config.Name)
			if err := a.stopLocalAggregator(ctx, old); err != nil {
				return err
			}
		}
		localAggregator := NewLocalAggregator(config.Config, config.Feeds, a.Bus, a.LatestFeedDataMap, a.LocalAggregateValueMap)
		if err := a.startLocalAggregator(ctx, localAggregator); err != nil {
			return err
		}
		localAggregators[config.ID] = localAggregator
		return nil
	}
	// fetchers to stop once no aggregator needs them
	var replaced []*Fetcher
	defer func() {
		for _, fetcher := range replaced {
			_ = a.stopFetcher(ctx, fetcher) // fails only if never started
		}
	}()

	// Pairs without a new source first: dropping a bad source or changing a
	// setting must not wait for exchange connections, which can take minutes.
	loaded := make(map[int32]bool, len(configs))
	var withNewFeeds []nodeconfig.ConfigFeeds
	for _, config := range configs {
		loaded[config.ID] = true
		if hasNewFeed(localAggregators[config.ID], config.Feeds) {
			withNewFeeds = append(withNewFeeds, config)
			continue
		}
		old, err := startNewFetcher(config)
		if err != nil {
			return "", err
		}
		if err := switchAggregator(config); err != nil {
			return "", err
		}
		if old != nil {
			if err := a.stopFetcher(ctx, old); err != nil {
				return "", err
			}
		}
	}
	for id, localAggregator := range localAggregators {
		if loaded[id] {
			continue
		}
		if fetcher := fetchers[id]; fetcher != nil {
			if err := a.stopFetcher(ctx, fetcher); err != nil {
				return "", err
			}
			delete(fetchers, id)
		}
		if err := a.stopLocalAggregator(ctx, localAggregator); err != nil {
			return "", err
		}
		delete(localAggregators, id)
		removed = append(removed, localAggregator.Name)
	}

	// Then the pairs with a new source. Their aggregators switch only once the new
	// sources have data (or the wait is over), and what they read until then stops
	// only after the switch: neither an aggregator below its quorum nor one that
	// repeats the last value of a stopped source.
	connections, err := a.WebsocketFetcher.BeginUpdate(ctx, configs)
	if err != nil {
		return "", err
	}
	defer connections.Finish()
	begin := time.Now()
	for _, config := range withNewFeeds {
		old, err := startNewFetcher(config)
		if old != nil {
			replaced = append(replaced, old)
		}
		if err != nil {
			return "", err
		}
	}
	a.awaitHTTPFeeds(ctx, localAggregators, withNewFeeds, begin)
	for _, config := range withNewFeeds {
		if err := switchAggregator(config); err != nil {
			return "", err
		}
	}

	return updateSummary(added, changed, removed, connections.Changed(), len(configs)), nil
}

// hasNewFeed reports whether feeds has one that the running aggregator old
// (nil: none) does not read; a redefined feed has a new ID (nodeconfig).
func hasNewFeed(old *LocalAggregator, feeds []Feed) bool {
	if old == nil {
		return true
	}
	return slices.ContainsFunc(feeds, func(feed Feed) bool { return !old.reads(feed) })
}

func (c *LocalAggregator) reads(feed Feed) bool {
	return c != nil && slices.ContainsFunc(c.Feeds, func(known Feed) bool { return known.ID == feed.ID })
}

// awaitHTTPFeeds returns once every HTTP feed that is new to its pair was
// fetched since begin, or after the longest of their fetch intervals plus one
// request timeout, at most httpFeedWaitMax.
func (a *App) awaitHTTPFeeds(ctx context.Context, running map[int32]*LocalAggregator, configs []nodeconfig.ConfigFeeds, begin time.Time) {
	var waiting []int32
	var timeout time.Duration
	for _, config := range configs {
		for _, feed := range config.HTTPFeeds {
			if running[config.ID].reads(feed) {
				continue
			}
			waiting = append(waiting, feed.ID)
			timeout = max(timeout, time.Duration(config.FetchInterval)*time.Millisecond+FetcherRequestTimeout)
		}
	}
	deadline := time.Now().Add(min(timeout, httpFeedWaitMax))
	for {
		a.LatestFeedDataMap.Mu.RLock()
		waiting = slices.DeleteFunc(waiting, func(id int32) bool {
			data := a.LatestFeedDataMap.FeedDataMap[id]
			return data != nil && data.Timestamp != nil && data.Timestamp.After(begin)
		})
		a.LatestFeedDataMap.Mu.RUnlock()
		if len(waiting) == 0 || !time.Now().Before(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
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
