package fetcher

import (
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// frozenFeedTracker remembers, per feed of one LocalAggregator, the last value
// seen and when it last changed, plus which feeds are currently excluded as
// frozen (so exclusion is logged on the transition only). It holds feed IDs of
// the aggregator's fixed feed set (aggregators are recreated on refresh), so it
// cannot grow without bound; a recreated aggregator starts with every feed
// "changed now", so nothing is excluded before one full window was observed.
type frozenFeedTracker struct {
	mu     sync.Mutex
	last   map[int32]feedValueChange
	frozen map[int32]time.Time // feed ID -> excluded since
}

type feedValueChange struct {
	value     float64
	changedAt time.Time
}

// minFeedsForFrozenCheck: with fewer sources there is no majority of peers to
// judge a quiet source against.
const minFeedsForFrozenCheck = 3

// filterFrozenFeeds drops a source whose value has not changed for longer than
// the config's FrozenAfter while more than half of the config's other sources
// changed within that window: a source that answers but keeps returning an old
// price (e.g. one that stopped at its own session close) while the market
// still moves. When most sources are quiet (whole market closed or quiet)
// nothing is dropped, so this makes no calendar decision. Disabled when
// FrozenAfter is unset or <= 0.
func (c *LocalAggregator) filterFrozenFeeds(feeds []*FeedData, now time.Time) []*FeedData {
	if c.Config.FrozenAfter == nil || *c.Config.FrozenAfter <= 0 {
		return feeds
	}
	window := time.Duration(*c.Config.FrozenAfter) * time.Millisecond

	t := &c.frozenFeeds
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.last == nil {
		t.last = make(map[int32]feedValueChange, len(feeds))
	}
	for _, fd := range feeds {
		prev, ok := t.last[fd.FeedID]
		if !ok || prev.value != fd.Value {
			t.last[fd.FeedID] = feedValueChange{value: fd.Value, changedAt: now}
		}
	}

	if len(feeds) < minFeedsForFrozenCheck {
		t.reconcile(c, feeds, nil, now, window)
		return feeds
	}

	moving := 0
	for _, fd := range feeds {
		if now.Sub(t.last[fd.FeedID].changedAt) <= window {
			moving++
		}
	}

	kept := make([]*FeedData, 0, len(feeds))
	excluded := map[int32]movingPeers{}
	others := len(feeds) - 1
	for _, fd := range feeds {
		unchanged := now.Sub(t.last[fd.FeedID].changedAt)
		if unchanged > window {
			// fd itself is not moving, so all moving sources are its peers
			if moving*2 > others {
				excluded[fd.FeedID] = movingPeers{moving: moving, others: others, unchanged: unchanged, value: fd.Value}
				continue
			}
		}
		kept = append(kept, fd)
	}
	t.reconcile(c, feeds, excluded, now, window)
	return kept
}

type movingPeers struct {
	moving, others int
	unchanged      time.Duration
	value          float64
}

// reconcile logs transitions: a newly excluded feed logs a warning; a marked
// feed present in this pass but not excluded logs an info line and is cleared.
// Marked feeds absent from this pass (e.g. dropped as stale) keep their mark.
// Caller holds t.mu.
func (t *frozenFeedTracker) reconcile(c *LocalAggregator, feeds []*FeedData, excluded map[int32]movingPeers, now time.Time, window time.Duration) {
	for id, e := range excluded {
		if _, ok := t.frozen[id]; ok {
			continue
		}
		if t.frozen == nil {
			t.frozen = make(map[int32]time.Time)
		}
		t.frozen[id] = now
		log.Warn().Str("Player", "LocalAggregator").
			Str("config", c.Name).
			Int32("feedID", id).
			Dur("unchanged", e.unchanged).
			Dur("frozenAfter", window).
			Int("movingPeers", e.moving).
			Int("peers", e.others).
			Float64("value", e.value).
			Msg("excluding frozen feed from aggregation")
	}
	if len(t.frozen) == 0 {
		return
	}
	for _, fd := range feeds {
		if _, marked := t.frozen[fd.FeedID]; !marked {
			continue
		}
		if _, still := excluded[fd.FeedID]; still {
			continue
		}
		delete(t.frozen, fd.FeedID)
		log.Info().Str("Player", "LocalAggregator").
			Str("config", c.Name).
			Int32("feedID", fd.FeedID).
			Msg("feed no longer excluded as frozen")
	}
}
