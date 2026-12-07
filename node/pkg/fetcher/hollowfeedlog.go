package fetcher

import (
	"sync"

	"github.com/rs/zerolog/log"
)

// hollowFeedLog remembers which feeds dropHollowFeeds currently drops, so a
// feed is logged once when it starts being dropped and once when it is used
// again, not every aggregation round.
type hollowFeedLog struct {
	mu      sync.Mutex
	dropped map[int32]bool
}

// note records one round: dropped feeds were removed as hollow, used feeds
// go into the aggregate. Feeds in neither (e.g. stale) keep their state.
func (l *hollowFeedLog) note(config string, dropped, used []*FeedData) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, fd := range dropped {
		if l.dropped[fd.FeedID] {
			continue
		}
		if l.dropped == nil {
			l.dropped = make(map[int32]bool)
		}
		l.dropped[fd.FeedID] = true
		log.Info().Str("Player", "LocalAggregator").Str("config", config).Int32("feedId", fd.FeedID).
			Float64("bid", fd.Bid).Float64("ask", fd.Ask).Float64("lastTrade", fd.Value).
			Msg("dropping hollow-book feed")
	}
	for _, fd := range used {
		if !l.dropped[fd.FeedID] {
			continue
		}
		delete(l.dropped, fd.FeedID)
		log.Info().Str("Player", "LocalAggregator").Str("config", config).Int32("feedId", fd.FeedID).
			Msg("hollow-book feed used again")
	}
}
