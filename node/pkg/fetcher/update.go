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

// pendingPair is a pair that is to switch to its new config.
type pendingPair struct {
	config   nodeconfig.ConfigFeeds
	started  bool     // a new fetcher runs next to previous
	previous *Fetcher // to stop after the switch (nil: none)
	// gained and dropped are the pairs whose values this one starts and stops to
	// multiply by; both if it uses one in another way
	gained, dropped []string
	// dropValue: a changed pair starts to use this one's value, whose unit may
	// change, so that the old value must not outlive the switch
	dropValue bool
	switched  bool
}

// pendingGroup is pairs that switch together, usually one: a pair must not combine
// its old settings with the new value of another changed pair, e.g. when both
// change the direction of a rate.
type pendingGroup struct {
	pairs    []*pendingPair
	deadline time.Time
}

// update applies the config store to the running app, restarting only what
// changed: the pairs whose settings or feeds differ, and the exchange
// connections whose feeds differ (websocketfetcher.App.BeginUpdate). It returns
// a summary for the admin response. A stopped app is refreshed instead, which
// starts it.
//
// A pair (or group, see pendingGroup) switches as soon as everything it reads has
// data, or its wait is over;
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
	var pairs []*pendingPair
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
		gained, dropped := multiplierChanges(old, config)
		pairs = append(pairs, &pendingPair{config: config, gained: gained, dropped: dropped})
	}

	// Pairs that miss nothing first: dropping a bad source or changing a setting
	// must not depend on new connections.
	changedPairs := make(map[string]*pendingPair, len(pairs))
	for _, pair := range pairs {
		changedPairs[pair.config.Name] = pair
	}
	for _, pair := range pairs {
		for _, name := range pair.gained {
			if used := changedPairs[name]; used != nil {
				used.dropValue = len(used.gained)+len(used.dropped)+len(a.newFeedsOf(used)) > 0
			}
		}
	}
	var immediate, pending []*pendingGroup
	for _, group := range a.groupPairs(pairs) {
		if a.missesNothing(group) {
			immediate = append(immediate, group)
		} else {
			pending = append(pending, group)
		}
	}
	if err := a.startGroupFetchers(ctx, immediate); err != nil {
		return "", err
	}
	for _, group := range immediate {
		if err := a.switchGroup(ctx, group); err != nil {
			return "", err
		}
	}
	a.syncMetrics()
	a.dropUnreadData()

	connections, err := a.WebsocketFetcher.BeginUpdate(ctx, configs)
	if err != nil {
		return "", err
	}
	if err := a.startGroupFetchers(ctx, pending); err != nil {
		return "", err
	}
	a.setDeadlines(pending)

	waitCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	a.setInterrupt(interrupt)
	defer a.setInterrupt(nil)
	ticker := time.NewTicker(updatePollInterval)
	defer ticker.Stop()
	for {
		var waiting []*pendingGroup
		for _, group := range pending {
			if time.Now().Before(group.deadline) && !a.groupReady(group, changedPairs) {
				waiting = append(waiting, group)
				continue
			}
			if err := a.switchGroup(ctx, group); err != nil {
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
			a.abandon(ctx, pending)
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

// groupPairs puts pairs that must switch together into one group: a pair that has
// to wait, and the changed pairs whose values it stops to use the way it does. A
// pair that waits for nothing switches at once, before those. One that only starts
// to use a value waits for the first new one (groupReady), so that the multiplier
// pair doesn't wait for it, unless both wait for each other.
func (a *App) groupPairs(pairs []*pendingPair) []*pendingGroup {
	groups := make(map[string]*pendingGroup, len(pairs))
	for _, pair := range pairs {
		groups[pair.config.Name] = &pendingGroup{pairs: []*pendingPair{pair}}
	}
	// a merge can make a group wait that did not: repeat
	for merged := true; merged; {
		merged = false
		for _, pair := range pairs {
			group := groups[pair.config.Name]
			if a.missesNothing(group) {
				continue
			}
			var linked []string
			for _, name := range pair.dropped {
				if a.runs(name) {
					linked = append(linked, name)
				}
			}
			for _, name := range pair.gained {
				if other := groups[name]; other != nil && waitsFor(other, group, groups) {
					linked = append(linked, name)
				}
			}
			for _, name := range linked {
				other := groups[name]
				if other == nil || other == groups[pair.config.Name] {
					continue
				}
				merged = true
				group.pairs = append(group.pairs, other.pairs...)
				for _, moved := range other.pairs {
					groups[moved.config.Name] = group
				}
			}
		}
	}
	var result []*pendingGroup
	for _, pair := range pairs {
		if group := groups[pair.config.Name]; !slices.Contains(result, group) {
			result = append(result, group)
		}
	}
	return result
}

// waitsFor reports whether group awaits target, directly or through others.
func waitsFor(group, target *pendingGroup, groups map[string]*pendingGroup) bool {
	seen := map[*pendingGroup]bool{group: true}
	for queue := []*pendingGroup{group}; len(queue) > 0; queue = queue[1:] {
		for _, name := range queue[0].awaited() {
			next := groups[name]
			if next == target {
				return true
			}
			if next != nil && !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	return false
}

func (a *App) runs(name string) bool {
	for _, localAggregator := range a.LocalAggregators {
		if localAggregator.Name == name {
			return true
		}
	}
	return false
}

func (a *App) newFeedsOf(pair *pendingPair) []Feed {
	return newFeeds(a.LocalAggregators[pair.config.ID], pair.config.Feeds)
}

// awaited returns the multipliers whose values the group needs to switch: the
// gained ones that don't switch with it.
func (g *pendingGroup) awaited() []string {
	var names []string
	for _, pair := range g.pairs {
		for _, name := range pair.gained {
			if !slices.ContainsFunc(g.pairs, func(p *pendingPair) bool { return p.config.Name == name }) {
				names = append(names, name)
			}
		}
	}
	return names
}

func (a *App) missesNothing(group *pendingGroup) bool {
	return len(group.awaited()) == 0 && !slices.ContainsFunc(group.pairs, func(pair *pendingPair) bool {
		return len(a.newFeedsOf(pair)) > 0
	})
}

// startGroupFetchers starts the new fetchers of groups, on error none.
func (a *App) startGroupFetchers(ctx context.Context, groups []*pendingGroup) error {
	for _, group := range groups {
		for _, pair := range group.pairs {
			if err := a.startPairFetcher(ctx, pair); err != nil {
				a.abandon(ctx, groups)
				return err
			}
		}
	}
	return nil
}

// startPairFetcher starts the fetcher for the pair's new config, unless the
// running one does the same. The previous one runs until startPair.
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

// switchGroup replaces the local aggregators of the group, then stops the
// previous fetchers.
func (a *App) switchGroup(ctx context.Context, group *pendingGroup) error {
	for _, pair := range group.pairs {
		if old := a.LocalAggregators[pair.config.ID]; old != nil {
			if err := a.stopLocalAggregator(ctx, old); err != nil {
				return err
			}
		}
	}
	for _, pair := range group.pairs {
		// Not always: other pairs that use the value miss it until the first new
		// one, a moment later.
		if pair.dropValue {
			a.LocalAggregateValueMap.Delete(pair.config.Name)
		}
	}
	for _, pair := range group.pairs {
		if err := a.startPair(ctx, pair); err != nil {
			return err
		}
		pair.switched = true
	}
	return nil
}

// startPair starts the pair's new local aggregator, then stops its previous
// fetcher.
func (a *App) startPair(ctx context.Context, pair *pendingPair) error {
	config := pair.config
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

// abandon stops the new fetchers of groups that did not switch; the previous ones
// still run.
func (a *App) abandon(ctx context.Context, groups []*pendingGroup) {
	var pairs []*pendingPair
	for _, group := range groups {
		pairs = append(pairs, group.pairs...)
	}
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
	a.LocalAggregateValueMap.Delete(localAggregator.Name)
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

// groupReady reports whether the new aggregators of the group have data they can
// use for every new feed, and every multiplier; one of the changed pairs must have
// switched (pendingPair.dropValue).
func (a *App) groupReady(group *pendingGroup, changed map[string]*pendingPair) bool {
	now := time.Now()
	for _, name := range group.awaited() {
		if pair := changed[name]; pair != nil && !pair.switched {
			return false
		}
		if value, ok := a.LocalAggregateValueMap.Get(name); !ok || now.Sub(value.Timestamp) > multiplierMaxAge {
			return false
		}
	}
	a.LatestFeedDataMap.Mu.RLock()
	defer a.LatestFeedDataMap.Mu.RUnlock()
	return !slices.ContainsFunc(group.pairs, func(pair *pendingPair) bool {
		return slices.ContainsFunc(a.newFeedsOf(pair), func(feed Feed) bool {
			data := a.LatestFeedDataMap.FeedDataMap[feed.ID]
			return data == nil || !hasPrice(data, pair.config.Config, now)
		})
	})
}

// hasPrice reports whether data is recent and has a price for config: only pairs
// priced by book mid can use a book without a trade.
func hasPrice(data *FeedData, config Config, now time.Time) bool {
	if config.PriceSource == PriceSourceMid && recent(data.BookTimestamp, now) {
		if _, ok := midPrice(data, now); ok {
			return true
		}
	}
	return !data.BookOnly && recent(data.Timestamp, now)
}

func recent(t *time.Time, now time.Time) bool {
	return t != nil && now.Sub(*t) < newFeedMaxAge
}

// dropUnreadData removes the values that no running aggregator reads and no
// running connection delivered, unless recent: a feed configured again (same definition, same ID) must not start with
// the value from back then.
func (a *App) dropUnreadData() {
	read := a.WebsocketFetcher.Supplied()
	for _, localAggregator := range a.LocalAggregators {
		for _, feed := range localAggregator.Feeds {
			read[feed.ID] = true
		}
	}
	now := time.Now()
	a.LatestFeedDataMap.Mu.Lock()
	defer a.LatestFeedDataMap.Mu.Unlock()
	maps.DeleteFunc(a.LatestFeedDataMap.FeedDataMap, func(id int32, data *FeedData) bool {
		return !read[id] && (data == nil || !recent(data.Timestamp, now) && !recent(data.BookTimestamp, now))
	})
}

// multiplierChanges returns the pairs whose values config multiplies by and the
// running aggregator old (nil: none) doesn't, or not in the same way (gained), and
// the reverse (dropped).
func multiplierChanges(old *LocalAggregator, config nodeconfig.ConfigFeeds) (gained, dropped []string) {
	before := map[string]string{}
	if old != nil {
		before = multiplierUses(old.Config, old.Feeds)
	}
	after := multiplierUses(config.Config, config.Feeds)
	for use, name := range after {
		if _, ok := before[use]; !ok {
			gained = append(gained, name)
		}
	}
	for use, name := range before {
		if _, ok := after[use]; !ok {
			dropped = append(dropped, name)
		}
	}
	return gained, dropped
}

// multiplierUses returns the names of the pairs that config multiplies by, by a key
// for how it does.
func multiplierUses(config Config, feeds []Feed) map[string]string {
	uses := make(map[string]string)
	if name := config.MultiplyBy; name != nil && *name != "" {
		uses[fmt.Sprintf("pair %s %t", *name, config.MultiplyByReciprocal)] = *name
	}
	for _, feed := range feeds {
		var definition struct {
			MultiplyBy *string `json:"multiplyBy"`
		}
		if json.Unmarshal(feed.Definition, &definition) == nil && definition.MultiplyBy != nil && *definition.MultiplyBy != "" {
			uses[fmt.Sprintf("feed %d", feed.ID)] = *definition.MultiplyBy
		}
	}
	return uses
}

// setDeadlines sets when each group switches at the latest: the time its new
// sources need, plus that of a multiplier pair that may be in another group.
func (a *App) setDeadlines(groups []*pendingGroup) {
	now := time.Now()
	last := now
	for _, group := range groups {
		group.deadline = now
		for _, pair := range group.pairs {
			for _, feed := range a.newFeedsOf(pair) {
				if _, typed := nodeconfig.FeedType(feed); typed {
					group.deadline = later(group.deadline, a.WebsocketFetcher.Deadline())
				} else {
					group.deadline = later(group.deadline, now.Add(newHTTPFeedTimeout))
				}
			}
		}
		last = later(last, group.deadline)
	}
	for _, group := range groups {
		if len(group.awaited()) > 0 {
			group.deadline = last.Add(newHTTPFeedTimeout)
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

// interruptUpdate ends the wait of a running update, see update. It reports
// whether there was such a wait.
func (a *App) interruptUpdate() bool {
	a.interruptMu.Lock()
	defer a.interruptMu.Unlock()
	if a.interrupt == nil {
		return false
	}
	a.interrupt()
	return true
}

// lockLifecycle locks lifecycleMu for a command. An update only waits for data,
// maybe for minutes: a stop or a newer config ends that wait. It reports false if
// something else is in progress, or another command already waits for its turn, so
// that commands never overtake each other.
func (a *App) lockLifecycle() bool {
	if !a.waiting.CompareAndSwap(false, true) {
		return false
	}
	defer a.waiting.Store(false)
	for interrupted := false; !a.lifecycleMu.TryLock(); time.Sleep(10 * time.Millisecond) {
		interrupted = a.interruptUpdate() || interrupted
		if !interrupted {
			return false
		}
	}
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
