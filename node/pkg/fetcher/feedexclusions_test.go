//nolint:all
package fetcher

import (
	"strings"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFeedExclusions_FrozenAndStale(t *testing.T) {
	la := frozenAgg(intPtr(15 * 60 * 1000))
	la.FeedDataFreshness = intPtr(5000)
	la.Feeds = []Feed{{ID: 1, Name: "cnbc:IDR-USD"}, {ID: 2, Name: "wise:IDR-USD"}, {ID: 3, Name: "coinbase:IDR-USD"}, {ID: 4, Name: "binance:IDR-USD"}}

	assert.Empty(t, la.feedExclusions())

	// feed 1 frozen while 2,3,4 move
	t0 := time.Now()
	la.filterFrozenFeeds([]*FeedData{fx(1, 100), fx(2, 100), fx(3, 100), fx(4, 100)}, t0)
	t1 := t0.Add(20 * time.Minute)
	la.filterFrozenFeeds([]*FeedData{fx(1, 100), fx(2, 101), fx(3, 102), fx(4, 103)}, t1)

	// feed 4 stale
	now := time.Now()
	old := now.Add(-time.Minute)
	la.filterStaleFeeds([]*FeedData{
		{FeedID: 2, Value: 1, Timestamp: &now, Polled: true},
		{FeedID: 4, Value: 1, Timestamp: &old, Polled: true},
	})

	got := map[string]metrics.FeedExclusion{}
	for _, e := range la.feedExclusions() {
		got[e.Feed+"/"+e.Reason] = e
	}
	require.Len(t, got, 2)
	fr := got["cnbc:IDR-USD/frozen"]
	assert.Equal(t, "IDR-USD", fr.Config)
	assert.Equal(t, t1, fr.Since)
	st, ok := got["binance:IDR-USD/stale"]
	require.True(t, ok)
	assert.False(t, st.Since.IsZero())

	// recovery removes the series
	la.filterFrozenFeeds([]*FeedData{fx(1, 104), fx(2, 105), fx(3, 106), fx(4, 107)}, t1.Add(time.Second))
	la.filterStaleFeeds([]*FeedData{{FeedID: 2, Value: 1, Timestamp: &now, Polled: true}, {FeedID: 4, Value: 1, Timestamp: &now, Polled: true}})
	assert.Empty(t, la.feedExclusions())
}

// The exported metric reads the current aggregators on scrape, so a refresh
// (new aggregator set) cannot leave a stale series behind.
func TestFeedExclusions_Metric(t *testing.T) {
	la := frozenAgg(intPtr(15 * 60 * 1000))
	la.Feeds = []Feed{{ID: 1, Name: "a:IDR-USD"}, {ID: 2, Name: "b:IDR-USD"}, {ID: 3, Name: "c:IDR-USD"}}
	t0 := time.Unix(1_800_000_000, 0)
	la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 1), fx(3, 1)}, t0)
	la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 2), fx(3, 3)}, t0.Add(20*time.Minute))

	aggs := []*LocalAggregator{la}
	metrics.SetFeedExclusions(func() []metrics.FeedExclusion {
		var out []metrics.FeedExclusion
		for _, a := range aggs {
			out = append(out, a.feedExclusions()...)
		}
		return out
	})
	t.Cleanup(func() { metrics.SetFeedExclusions(nil) })

	want := `
# HELP orakl_node_feed_excluded_since_timestamp_seconds Unix time since which a feed is excluded from its local aggregate, by reason (stale|frozen); absent while included
# TYPE orakl_node_feed_excluded_since_timestamp_seconds gauge
orakl_node_feed_excluded_since_timestamp_seconds{config="IDR-USD",feed="a:IDR-USD",reason="frozen"} 1.8000012e+09
`
	require.NoError(t, testutil.GatherAndCompare(prometheus.DefaultGatherer, strings.NewReader(want), "orakl_node_feed_excluded_since_timestamp_seconds"))

	// refreshed set without exclusions → series gone
	aggs = []*LocalAggregator{frozenAgg(intPtr(15 * 60 * 1000))}
	metrics.SetFeedExclusions(func() []metrics.FeedExclusion {
		var out []metrics.FeedExclusion
		for _, a := range aggs {
			out = append(out, a.feedExclusions()...)
		}
		return out
	})
	assert.Equal(t, 0, mustGatherCount(t, "orakl_node_feed_excluded_since_timestamp_seconds"))
}

func mustGatherCount(t *testing.T, name string) int {
	t.Helper()
	n, err := testutil.GatherAndCount(prometheus.DefaultGatherer, name)
	require.NoError(t, err)
	return n
}
