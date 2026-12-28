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

// update applies the config store to the running app, restarting only what
// changed: the pairs whose settings or feeds differ, and the exchange
// connections whose feeds differ (websocketfetcher.App.Update). It returns a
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
	apply := func(config nodeconfig.ConfigFeeds) error {
		fetcher := fetchers[config.ID]
		if !fetcher.matches(config.Config, config.HTTPFeeds) {
			if fetcher != nil {
				if err := a.stopFetcher(ctx, fetcher); err != nil {
					return err
				}
				delete(fetchers, config.ID)
			}
			if len(config.HTTPFeeds) > 0 {
				fetcher = NewFetcher(config.Config, config.HTTPFeeds, a.LatestFeedDataMap)
				if err := a.startFetcher(ctx, fetcher); err != nil {
					return err
				}
				fetchers[config.ID] = fetcher
				// spread the requests of many changed pairs, as startAllFetchers
				time.Sleep(time.Millisecond * time.Duration(rand.Intn(100)+50))
			}
		}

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
		if err := apply(config); err != nil {
			return "", err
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

	// Then the connections, so that a pair's new exchange feeds have data by the
	// time its aggregator counts them.
	connections, err := a.WebsocketFetcher.Update(ctx)
	if err != nil {
		return "", err
	}
	for _, config := range withNewFeeds {
		if err := apply(config); err != nil {
			return "", err
		}
	}

	return updateSummary(added, changed, removed, connections, len(configs)), nil
}

// hasNewFeed reports whether feeds has one that the running aggregator old
// (nil: none) does not read; a redefined feed has a new ID (nodeconfig).
func hasNewFeed(old *LocalAggregator, feeds []Feed) bool {
	if old == nil {
		return true
	}
	return slices.ContainsFunc(feeds, func(feed Feed) bool {
		return !slices.ContainsFunc(old.Feeds, func(known Feed) bool { return known.ID == feed.ID })
	})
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
