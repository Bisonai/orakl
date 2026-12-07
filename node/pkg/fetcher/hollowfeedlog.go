package fetcher

import (
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// hollowLogInterval is the least time between two log lines for one feed, so
// a feed whose spread hovers around MidMaxSpreadRatio, flipping every
// aggregation round, logs at most once a minute.
const hollowLogInterval = time.Minute

// hollowFeedLog remembers which feeds dropHollowFeeds currently drops, so a
// feed is logged when it starts being dropped and when it is used again, not
// every aggregation round.
type hollowFeedLog struct {
	mu      sync.Mutex
	dropped map[int32]bool
	// lastLog and flips rate-limit the lines per feed: flips counts the
	// state changes since the last line and is reported with the next one.
	lastLog map[int32]time.Time
	flips   map[int32]int
}

// note records one round: dropped feeds were removed as hollow, used feeds
// go into the aggregate. Feeds in neither (e.g. stale) keep their state.
func (l *hollowFeedLog) note(config string, dropped, used []*FeedData) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(dropped) == 0 && len(l.dropped) == 0 {
		return
	}
	now := time.Now()
	for _, fd := range dropped {
		if l.dropped[fd.FeedID] {
			continue
		}
		if l.dropped == nil {
			l.dropped = make(map[int32]bool)
		}
		l.dropped[fd.FeedID] = true
		if l.shouldLog(fd.FeedID, now) {
			log.Info().Str("Player", "LocalAggregator").Str("config", config).Int32("feedId", fd.FeedID).
				Float64("bid", fd.Bid).Float64("ask", fd.Ask).Float64("lastTrade", fd.Value).
				Int("flips", l.takeFlips(fd.FeedID)).Msg("dropping hollow-book feed")
		}
	}
	for _, fd := range used {
		if !l.dropped[fd.FeedID] {
			continue
		}
		delete(l.dropped, fd.FeedID)
		if l.shouldLog(fd.FeedID, now) {
			log.Info().Str("Player", "LocalAggregator").Str("config", config).Int32("feedId", fd.FeedID).
				Int("flips", l.takeFlips(fd.FeedID)).Msg("hollow-book feed used again")
		}
	}
}

// shouldLog reports whether a state change of the feed at now gets a log
// line; a suppressed change is counted in flips.
func (l *hollowFeedLog) shouldLog(id int32, now time.Time) bool {
	if last, ok := l.lastLog[id]; ok && now.Sub(last) < hollowLogInterval {
		if l.flips == nil {
			l.flips = make(map[int32]int)
		}
		l.flips[id]++
		return false
	}
	if l.lastLog == nil {
		l.lastLog = make(map[int32]time.Time)
	}
	l.lastLog[id] = now
	return true
}

// takeFlips returns and resets the suppressed state changes of the feed.
func (l *hollowFeedLog) takeFlips(id int32) int {
	n := l.flips[id]
	delete(l.flips, id)
	return n
}
