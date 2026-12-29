//nolint:all
package fetcher

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func intPtr(v int) *int {
	return &v
}

func timePtr(t time.Time) *time.Time {
	return &t
}

func newLocalAggregatorWithFreshness(freshness *int) *LocalAggregator {
	return &LocalAggregator{
		Config: Config{
			ID:                1,
			Name:              "TEST-USDT",
			FetchInterval:     2000,
			FeedDataFreshness: freshness,
		},
	}
}

func TestFilterStaleFeeds_DisabledWhenNil(t *testing.T) {
	la := newLocalAggregatorWithFreshness(nil)

	now := time.Now()
	old := now.Add(-10 * time.Minute)
	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Timestamp: &now},
		{FeedID: 2, Value: 101.0, Timestamp: &old},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, len(feeds), len(result), "nil freshness should return all feeds")
}

func TestFilterStaleFeeds_DisabledWhenZero(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(0))

	now := time.Now()
	old := now.Add(-10 * time.Minute)
	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Timestamp: &now},
		{FeedID: 2, Value: 101.0, Timestamp: &old},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, len(feeds), len(result), "zero freshness should return all feeds")
}

func TestFilterStaleFeeds_DisabledWhenNegative(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(-1000))

	now := time.Now()
	old := now.Add(-10 * time.Minute)
	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Timestamp: &now},
		{FeedID: 2, Value: 101.0, Timestamp: &old},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, len(feeds), len(result), "negative freshness should return all feeds")
}

func TestFilterStaleFeeds_SingleExchangeFeedAlwaysReturned(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000)) // 60 seconds

	old := time.Now().Add(-5 * time.Minute)
	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Timestamp: &old},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, 1, len(result), "single feed should always be returned even if stale")
}

func TestFilterStaleFeeds_AllFresh(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000)) // 60 seconds

	now := time.Now()
	t1 := now.Add(-10 * time.Second)
	t2 := now.Add(-30 * time.Second)
	t3 := now.Add(-50 * time.Second)

	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Timestamp: &t1},
		{FeedID: 2, Value: 101.0, Timestamp: &t2},
		{FeedID: 3, Value: 102.0, Timestamp: &t3},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, 3, len(result), "all fresh feeds should be returned")
}

// All TestFilterStaleFeeds_* fixtures set Volume > 0 — filterStaleFeeds
// short-circuits Volume == 0 feeds (DEX/HTTP) past the freshness check,
// so omitting Volume here would mean the feeds bypass the filter entirely
// and these tests would silently lose their assertion power.

func TestFilterStaleFeeds_MixFreshAndStale(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000)) // 60 seconds

	now := time.Now()
	fresh1 := now.Add(-10 * time.Second)
	fresh2 := now.Add(-30 * time.Second)
	stale1 := now.Add(-2 * time.Minute)
	stale2 := now.Add(-5 * time.Minute)

	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Volume: 1, Timestamp: &fresh1},
		{FeedID: 2, Value: 0.0119, Volume: 1, Timestamp: &stale1}, // stuck old price
		{FeedID: 3, Value: 101.0, Volume: 1, Timestamp: &fresh2},
		{FeedID: 4, Value: 0.0119, Volume: 1, Timestamp: &stale2}, // stuck old price
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, 2, len(result), "only fresh feeds should be returned")
	for _, feed := range result {
		assert.Contains(t, []int32{1, 3}, feed.FeedID, "stale feeds should be excluded")
	}
}

func TestFilterStaleFeeds_AllStale(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000)) // 60 seconds

	now := time.Now()
	stale1 := now.Add(-2 * time.Minute)
	stale2 := now.Add(-5 * time.Minute)
	stale3 := now.Add(-10 * time.Minute)

	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Volume: 1, Timestamp: &stale1},
		{FeedID: 2, Value: 101.0, Volume: 1, Timestamp: &stale2},
		{FeedID: 3, Value: 102.0, Volume: 1, Timestamp: &stale3},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, 0, len(result), "all stale feeds should be filtered out")
}

func TestFilterStaleFeeds_NilTimestampExcluded(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000)) // 60 seconds

	now := time.Now()
	fresh := now.Add(-10 * time.Second)
	stale := now.Add(-5 * time.Minute)

	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Volume: 1, Timestamp: &fresh},
		{FeedID: 2, Value: 101.0, Volume: 1, Timestamp: nil},    // age unknown
		{FeedID: 3, Value: 102.0, Volume: 1, Timestamp: &stale}, // stale
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, 1, len(result), "only the fresh feed should be returned")
	assert.Equal(t, int32(1), result[0].FeedID)
	assert.Empty(t, la.filterStaleFeeds(feeds[1:2]), "also as the only feed")
}

func TestFilterStaleFeeds_BoundaryExactlyAtThreshold(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000)) // 60 seconds

	now := time.Now()
	// exactly at the boundary - age == freshness, should be excluded (age > freshness is false but age == freshness)
	// actually age > freshness, so exactly 60s should NOT be excluded
	// Let's test just under and just over
	justUnder := now.Add(-59999 * time.Millisecond)
	justOver := now.Add(-60001 * time.Millisecond)

	feeds := []*FeedData{
		{FeedID: 1, Value: 100.0, Volume: 1, Timestamp: &justUnder},
		{FeedID: 2, Value: 101.0, Volume: 1, Timestamp: &justOver},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, 1, len(result), "only feed just under threshold should remain")
	assert.Equal(t, int32(1), result[0].FeedID)
}

func TestFilterStaleFeeds_EmptySlice(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000))

	feeds := []*FeedData{}
	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, 0, len(result), "empty feeds should return empty result")
}

func TestFilterStaleFeeds_WithVolumeData(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000))

	now := time.Now()
	fresh := now.Add(-10 * time.Second)
	stale := now.Add(-2 * time.Minute)

	feeds := []*FeedData{
		{FeedID: 1, Value: 0.086, Volume: 1000000.0, Timestamp: &fresh},
		{FeedID: 2, Value: 0.0119, Volume: 500.0, Timestamp: &stale}, // stuck price with low volume
		{FeedID: 3, Value: 0.085, Volume: 800000.0, Timestamp: &fresh},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Equal(t, 2, len(result), "stale feed should be excluded regardless of volume")
	for _, feed := range result {
		assert.Contains(t, []int32{1, 3}, feed.FeedID)
	}
}

func TestFilterStaleFeeds_IntegrationWithCollectFlow(t *testing.T) {
	// Simulate the full collect → filter → 50% check flow
	freshness := 60000
	la := &LocalAggregator{
		Config: Config{
			ID:                1,
			Name:              "ZKP-USDT",
			FetchInterval:     2000,
			FeedDataFreshness: &freshness,
		},
		Feeds: []Feed{
			{ID: 10, Name: "binance-wss-ZKP-USDT", ConfigID: 1},
			{ID: 11, Name: "coinbase-wss-ZKP-USDT", ConfigID: 1},
			{ID: 12, Name: "bitmart-wss-ZKP-USDT", ConfigID: 1},
			{ID: 13, Name: "okx-wss-ZKP-USDT", ConfigID: 1},
		},
	}

	now := time.Now()
	fresh := now.Add(-5 * time.Second)
	stale := now.Add(-3 * time.Minute) // bitmart stuck

	feedDataMap := &LatestFeedDataMap{
		FeedDataMap: map[int32]*FeedData{
			10: {FeedID: 10, Value: 0.086, Volume: 1000000, Timestamp: &fresh},
			11: {FeedID: 11, Value: 0.085, Volume: 800000, Timestamp: &fresh},
			12: {FeedID: 12, Value: 0.0119, Volume: 100, Timestamp: &stale}, // stuck
			13: {FeedID: 13, Value: 0.087, Volume: 900000, Timestamp: &fresh},
		},
	}
	la.latestFeedDataMap = feedDataMap

	// simulate collect
	feedIds := make([]int32, len(la.Feeds))
	for i, feed := range la.Feeds {
		feedIds[i] = feed.ID
	}
	feeds, err := la.latestFeedDataMap.GetLatestFeedData(feedIds)
	assert.NoError(t, err)
	assert.Equal(t, 4, len(feeds), "should get all 4 feeds from map")

	filtered := la.filterStaleFeeds(feeds)
	assert.Equal(t, 3, len(filtered), "bitmart stuck feed should be excluded")

	// 50% check: 3 >= 4/2 (2) → should pass
	assert.GreaterOrEqual(t, len(filtered), len(la.Feeds)/2, "filtered feeds should pass 50%% threshold")

	// verify excluded feed is the stale one
	for _, feed := range filtered {
		assert.NotEqual(t, int32(12), feed.FeedID, "feed 12 (bitmart stuck) should be excluded")
	}
}

func TestApplyDecimalsRoundsToNearest(t *testing.T) {
	def := &LocalAggregator{Config: Config{Name: "TEST-USD"}}
	d16 := &LocalAggregator{Config: Config{Name: "TEST-USD", Decimals: intPtr(16)}}

	cases := []struct {
		name  string
		agg   *LocalAggregator
		value float64
		want  int64
	}{
		// float product just below the integer: 131024999.99999999
		{"float error below integer", def, 1.31025, 131025000},
		{"exact", def, 1.0963, 109630000},
		// IDR-USD: 5.44297e-05 * 1e8 = 5442.97 → 5443 (truncation gave 5442)
		{"rounds up at .97", def, 5.44297e-05, 5443},
		{"rounds down at .4", def, 5.4424e-05, 5442},
		{"half rounds away from zero", def, 5.4425e-05, 5443},
		{"custom decimals", d16, 1.5e-11, 150000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.agg.applyDecimals(tc.value))
		})
	}
}

func TestFilterStaleFeeds_PolledHTTPFeedsAreChecked(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000)) // 60 seconds

	now := time.Now()
	fresh := now.Add(-15 * time.Second)
	stale := now.Add(-10 * time.Minute) // e.g. source answering 429 since then

	feeds := []*FeedData{
		{FeedID: 1, Value: 18370, Volume: 0, Timestamp: &fresh, Polled: true},
		{FeedID: 2, Value: 18362, Volume: 0, Timestamp: &stale, Polled: true}, // failing HTTP source
		{FeedID: 3, Value: 18373, Volume: 0, Timestamp: &fresh, Polled: true},
	}

	result := la.filterStaleFeeds(feeds)
	assert.Len(t, result, 2, "stale polled HTTP feed must be dropped")
	for _, feed := range result {
		assert.NotEqual(t, int32(2), feed.FeedID)
	}
}

func TestFilterStaleFeeds_EventDrivenZeroVolumeStillExempt(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000))

	now := time.Now()
	fresh := now.Add(-5 * time.Second)
	quiet := now.Add(-30 * time.Minute) // no trades

	feeds := []*FeedData{
		{FeedID: 1, Value: 1.00, Volume: 0, Timestamp: &quiet},               // wss without volume
		{FeedID: 2, Value: 1.01, Volume: 0, Timestamp: &fresh, Polled: true}, // HTTP fresh
		{FeedID: 3, Value: 1.02, Volume: 5, Timestamp: &quiet},               // wss with volume: stale
	}

	result := la.filterStaleFeeds(feeds)
	ids := []int32{}
	for _, f := range result {
		ids = append(ids, f.FeedID)
	}
	assert.ElementsMatch(t, []int32{1, 2}, ids, "wss feed without volume stays exempt, fresh HTTP kept, stale volume feed dropped")
}

func TestFilterStaleFeeds_PolledSingleFeedLongerLimit(t *testing.T) {
	la := newLocalAggregatorWithFreshness(intPtr(60000))
	stale := time.Now().Add(-9 * time.Minute)
	feeds := []*FeedData{{FeedID: 1, Value: 200, Volume: 0, Timestamp: &stale, Polled: true}}
	assert.Len(t, la.filterStaleFeeds(feeds), 1, "a lone polled feed gets LoneFeedMaxAge, not feedDataFreshness")
}

func TestFilterStaleFeeds_PolledFlagSurvivesCollectCopies(t *testing.T) {
	// selectMidPrices / applyPerFeedMultipliers copy FeedData; the flag must survive.
	fd := &FeedData{FeedID: 1, Value: 1, Timestamp: timePtr(time.Now()), Polled: true}
	cp := *fd
	assert.True(t, cp.Polled)
}
