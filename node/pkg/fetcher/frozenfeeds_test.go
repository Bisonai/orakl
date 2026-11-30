//nolint:all
package fetcher

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func frozenAgg(frozenAfterMs *int) *LocalAggregator {
	return &LocalAggregator{Config: Config{ID: 1, Name: "IDR-USD", FrozenAfter: frozenAfterMs}}
}

func fx(id int32, v float64) *FeedData { return &FeedData{FeedID: id, Value: v, Polled: true} }

func ids(feeds []*FeedData) []int32 {
	out := []int32{}
	for _, f := range feeds {
		out = append(out, f.FeedID)
	}
	return out
}

func TestFilterFrozenFeeds_DisabledWhenUnset(t *testing.T) {
	for _, la := range []*LocalAggregator{frozenAgg(nil), frozenAgg(intPtr(0)), frozenAgg(intPtr(-1))} {
		t0 := time.Now()
		feeds := []*FeedData{fx(1, 1), fx(2, 1), fx(3, 1)}
		la.filterFrozenFeeds(feeds, t0)
		got := la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 2), fx(3, 3)}, t0.Add(time.Hour))
		assert.Len(t, got, 3)
	}
}

func TestFilterFrozenFeeds_FrozenWhilePeersMoveIsExcludedAndRecovers(t *testing.T) {
	la := frozenAgg(intPtr(15 * 60 * 1000)) // 15 min
	t0 := time.Now()

	// first sight: everything "changed now" → nothing excluded
	assert.Len(t, la.filterFrozenFeeds([]*FeedData{fx(1, 100), fx(2, 100), fx(3, 100), fx(4, 100)}, t0), 4)

	// 20 min later: 2,3,4 moved, 1 (e.g. cnbc after its session close) did not
	t1 := t0.Add(20 * time.Minute)
	got := la.filterFrozenFeeds([]*FeedData{fx(1, 100), fx(2, 101), fx(3, 102), fx(4, 103)}, t1)
	assert.ElementsMatch(t, []int32{2, 3, 4}, ids(got))
	_, marked := la.frozenFeeds.frozen[1]
	assert.True(t, marked)

	// still frozen on the next pass, peers keep moving
	got = la.filterFrozenFeeds([]*FeedData{fx(1, 100), fx(2, 104), fx(3, 105), fx(4, 106)}, t1.Add(time.Second))
	assert.ElementsMatch(t, []int32{2, 3, 4}, ids(got))

	// source 1 updates again → back in, mark cleared
	got = la.filterFrozenFeeds([]*FeedData{fx(1, 107), fx(2, 107), fx(3, 108), fx(4, 109)}, t1.Add(2*time.Second))
	assert.ElementsMatch(t, []int32{1, 2, 3, 4}, ids(got))
	_, marked = la.frozenFeeds.frozen[1]
	assert.False(t, marked)
}

func TestFilterFrozenFeeds_QuietMarketKeepsEveryone(t *testing.T) {
	la := frozenAgg(intPtr(15 * 60 * 1000))
	t0 := time.Now()
	la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 2), fx(3, 3), fx(4, 4)}, t0)
	// weekend-like: only one of four keeps changing (e.g. coinbase)
	got := la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 2), fx(3, 3), fx(4, 5)}, t0.Add(2*time.Hour))
	assert.Len(t, got, 4, "no majority of peers moving → nothing excluded")
	// all quiet
	got = la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 2), fx(3, 3), fx(4, 5)}, t0.Add(4*time.Hour))
	assert.Len(t, got, 4)
}

func TestFilterFrozenFeeds_ExactlyHalfPeersMovingIsNotEnough(t *testing.T) {
	la := frozenAgg(intPtr(60 * 1000))
	t0 := time.Now()
	la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 1), fx(3, 1), fx(4, 1), fx(5, 1)}, t0)
	// 2 of the 4 peers of feed 1 moved (not more than half)
	got := la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 2), fx(3, 2), fx(4, 1), fx(5, 1)}, t0.Add(2*time.Minute))
	assert.Len(t, got, 5)
}

func TestFilterFrozenFeeds_FewerThanThreeSourcesUnchanged(t *testing.T) {
	la := frozenAgg(intPtr(60 * 1000))
	t0 := time.Now()
	la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 1)}, t0)
	got := la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 2)}, t0.Add(time.Hour))
	assert.Len(t, got, 2)
}

func TestFilterFrozenFeeds_AbsentFeedKeepsMark(t *testing.T) {
	la := frozenAgg(intPtr(60 * 1000))
	t0 := time.Now()
	la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 1), fx(3, 1), fx(4, 1)}, t0)
	la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 2), fx(3, 2), fx(4, 2)}, t0.Add(2*time.Minute))
	_, marked := la.frozenFeeds.frozen[1]
	assert.True(t, marked)
	// feed 1 dropped earlier (e.g. stale) → absent from this pass, keeps its mark
	la.filterFrozenFeeds([]*FeedData{fx(2, 3), fx(3, 3), fx(4, 3)}, t0.Add(3*time.Minute))
	_, marked = la.frozenFeeds.frozen[1]
	assert.True(t, marked)
}

func TestFilterFrozenFeeds_LogsOnlyOnTransition(t *testing.T) {
	la := frozenAgg(intPtr(60 * 1000))
	t0 := time.Now()
	la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, 1), fx(3, 1)}, t0)
	for i := 0; i < 5; i++ {
		la.filterFrozenFeeds([]*FeedData{fx(1, 1), fx(2, float64(10+i)), fx(3, float64(20+i))}, t0.Add(time.Duration(2+i)*time.Minute))
	}
	assert.Len(t, la.frozenFeeds.frozen, 1, "one mark, not one per pass")
}
