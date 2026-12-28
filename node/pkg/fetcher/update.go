package fetcher

import (
	"context"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"time"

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

	// Connections first: on error nothing changed, and a pair's new exchange
	// feeds usually have data by the time its aggregator counts them.
	connections, err := a.WebsocketFetcher.Update(ctx)
	if err != nil {
		return "", err
	}

	// replaced, never modified: metrics read them on scrape (syncMetrics)
	fetchers := maps.Clone(a.Fetchers)
	localAggregators := maps.Clone(a.LocalAggregators)
	defer func() {
		a.Fetchers = fetchers
		a.LocalAggregators = localAggregators
		a.syncMetrics()
	}()

	var added, changed, removed []string
	loaded := make(map[int32]bool, len(configs))
	for _, config := range configs {
		loaded[config.ID] = true

		fetcher := fetchers[config.ID]
		if !fetcher.matches(config.Config, config.HTTPFeeds) {
			if fetcher != nil {
				if err := a.stopFetcher(ctx, fetcher); err != nil {
					return "", err
				}
				delete(fetchers, config.ID)
			}
			if len(config.HTTPFeeds) > 0 {
				fetcher = NewFetcher(config.Config, config.HTTPFeeds, a.LatestFeedDataMap)
				if err := a.startFetcher(ctx, fetcher); err != nil {
					return "", err
				}
				fetchers[config.ID] = fetcher
				// spread the requests of many changed pairs, as startAllFetchers
				time.Sleep(time.Millisecond * time.Duration(rand.Intn(100)+50))
			}
		}

		old := localAggregators[config.ID]
		if old != nil && old.Config.Equal(config.Config) && websocketfetcher.EqualFeeds(old.Feeds, config.Feeds) {
			continue
		}
		if old == nil {
			added = append(added, config.Name)
		} else {
			changed = append(changed, config.Name)
			if err := a.stopLocalAggregator(ctx, old); err != nil {
				return "", err
			}
		}
		localAggregator := NewLocalAggregator(config.Config, config.Feeds, a.Bus, a.LatestFeedDataMap, a.LocalAggregateValueMap)
		if err := a.startLocalAggregator(ctx, localAggregator); err != nil {
			return "", err
		}
		localAggregators[config.ID] = localAggregator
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

	return updateSummary(added, changed, removed, connections, len(configs)), nil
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
