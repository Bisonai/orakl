package fetcher

import "bisonai.com/orakl/node/pkg/metrics"

// feedExclusions lists this aggregator's feeds currently marked as excluded
// (stale or frozen) with the time of the exclusion, for the
// orakl_node_feed_excluded_since_timestamp_seconds metric. A feed can carry
// both marks: a frozen feed that then goes stale keeps its frozen mark until
// it is seen again (see reconcile).
func (c *LocalAggregator) feedExclusions() []metrics.FeedExclusion {
	names := make(map[int32]string, len(c.Feeds))
	for _, feed := range c.Feeds {
		names[feed.ID] = feed.Name
	}
	var out []metrics.FeedExclusion
	add := func(id int32, reason string, e metrics.FeedExclusion) {
		name, ok := names[id]
		if !ok {
			return
		}
		e.FeedLabels = metrics.FeedLabels{Config: c.Name, Feed: name}
		e.Reason = reason
		out = append(out, e)
	}

	c.staleFeeds.mu.Lock()
	for id, since := range c.staleFeeds.stale {
		add(id, metrics.ExclusionStale, metrics.FeedExclusion{Since: since})
	}
	c.staleFeeds.mu.Unlock()

	c.frozenFeeds.mu.Lock()
	for id, since := range c.frozenFeeds.frozen {
		add(id, metrics.ExclusionFrozen, metrics.FeedExclusion{Since: since})
	}
	c.frozenFeeds.mu.Unlock()
	return out
}
