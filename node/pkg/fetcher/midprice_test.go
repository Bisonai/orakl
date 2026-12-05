package fetcher

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newMidAggregator(priceSource string) *LocalAggregator {
	la := newLocalAggregatorWithFreshness(intPtr(60000))
	la.Config.PriceSource = priceSource
	return la
}

func bookFeed(id int32, last, bid, ask float64, tradeAge, bookAge time.Duration) *FeedData {
	now := time.Now()
	return &FeedData{
		FeedID: id, Value: last, Volume: 10,
		Timestamp: timePtr(now.Add(-tradeAge)),
		Bid:       bid, Ask: ask, BookTimestamp: timePtr(now.Add(-bookAge)),
	}
}

func TestSelectMidPrices_UsesMidOfValidBook(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	src := bookFeed(1, 222, 220, 221, 10*time.Minute, 5*time.Second)

	out := la.selectMidPrices([]*FeedData{src})

	require.Len(t, out, 1)
	assert.InDelta(t, 220.5, out[0].Value, 1e-9)
	assert.True(t, out[0].FromBook)
	assert.Equal(t, src.BookTimestamp, out[0].Timestamp, "timestamp is the book time")
	assert.Equal(t, 10.0, out[0].Volume, "24h volume is kept for weighting")
	// shared source entry is not mutated
	assert.Equal(t, 222.0, src.Value)
	assert.False(t, src.FromBook)
}

func TestSelectMidPrices_FallsBackToLastTrade(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	cases := map[string]*FeedData{
		"no book":         {FeedID: 1, Value: 100, Volume: 1, Timestamp: timePtr(time.Now())},
		"spread above 2%": bookFeed(2, 100, 98, 101, 0, 0),                 // 3.0%
		"stale book":      bookFeed(3, 100, 99.9, 100.1, 0, 6*time.Minute), // > MidBookMaxAge
		"crossed book":    bookFeed(4, 100, 101, 100, 0, 0),
		"one-sided book":  bookFeed(5, 100, 0, 100.1, 0, 0),
	}
	for name, fd := range cases {
		t.Run(name, func(t *testing.T) {
			out := la.selectMidPrices([]*FeedData{fd})
			require.Len(t, out, 1)
			assert.Same(t, fd, out[0], "feed passes through unchanged")
			assert.False(t, out[0].FromBook)
		})
	}
}

func TestSelectMidPrices_SpreadAtCapIsUsed(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	// (ask-bid)/mid = 2/100 = 2% exactly
	out := la.selectMidPrices([]*FeedData{bookFeed(1, 99, 99, 101, 0, 0)})
	assert.True(t, out[0].FromBook)
	assert.InDelta(t, 100.0, out[0].Value, 1e-9)
}

func TestSelectMidPrices_DisabledByDefault(t *testing.T) {
	la := newMidAggregator("")
	fd := bookFeed(1, 222, 220, 221, 0, 0)
	out := la.selectMidPrices([]*FeedData{fd})
	assert.Same(t, fd, out[0], "last trade without priceSource mid")
}

func TestFilterStaleFeeds_BookMidUsesBookAge(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	now := time.Now()
	feeds := []*FeedData{
		// book unchanged for 3 min: still a current price
		{FeedID: 1, Value: 220.5, Volume: 1, Timestamp: timePtr(now.Add(-3 * time.Minute)), FromBook: true},
		// last trade 3 min old: stale under feedDataFreshness 60 s
		{FeedID: 2, Value: 214, Volume: 1, Timestamp: timePtr(now.Add(-3 * time.Minute))},
		{FeedID: 3, Value: 215, Volume: 1, Timestamp: timePtr(now)},
	}
	out := la.filterStaleFeeds(feeds)
	ids := []int32{}
	for _, fd := range out {
		ids = append(ids, fd.FeedID)
	}
	assert.Equal(t, []int32{1, 3}, ids)
}

func TestCollect_MidThenStaleFilter(t *testing.T) {
	now := time.Now()
	data := &LatestFeedDataMap{FeedDataMap: map[int32]*FeedData{
		// quiet upbit: last trade 10 min old, live book -> mid
		1: bookFeed(1, 214, 212, 213, 10*time.Minute, 20*time.Second),
		// quiet CEX without book data: last trade 10 min old -> dropped
		2: {FeedID: 2, Value: 230, Volume: 5, Timestamp: timePtr(now.Add(-10 * time.Minute))},
		// active CEX without book data -> last trade kept
		3: {FeedID: 3, Value: 213, Volume: 5, Timestamp: timePtr(now)},
		// DEX (volume 0) -> unchanged
		4: {FeedID: 4, Value: 212.7, Timestamp: timePtr(now.Add(-10 * time.Minute))},
	}}
	la := newMidAggregator(PriceSourceMid)
	la.Feeds = []Feed{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	la.latestFeedDataMap = data

	out, err := la.collect(context.Background())
	require.NoError(t, err)

	got := map[int32]float64{}
	for _, fd := range out {
		got[fd.FeedID] = fd.Value
	}
	assert.Equal(t, map[int32]float64{1: 212.5, 3: 213, 4: 212.7}, got)
}

func bookOnlyFeed(id int32, bid, ask float64, bookAge time.Duration) *FeedData {
	ts := timePtr(time.Now().Add(-bookAge))
	return &FeedData{
		FeedID: id, Value: (bid + ask) / 2, Volume: 10, Timestamp: ts,
		Bid: bid, Ask: ask, BookTimestamp: ts, BookOnly: true,
	}
}

func TestSelectMidPrices_BookOnly(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	fd := bookOnlyFeed(1, 220, 221, 5*time.Second)
	out := la.selectMidPrices([]*FeedData{fd})
	require.Len(t, out, 1)
	assert.InDelta(t, 220.5, out[0].Value, 1e-9)
	assert.True(t, out[0].FromBook)
	assert.Equal(t, 10.0, out[0].Volume)

	// no last trade to fall back on: dropped when the mid is unusable
	for name, fd := range map[string]*FeedData{
		"spread above 2%": bookOnlyFeed(2, 98, 101, 0),
		"stale book":      bookOnlyFeed(3, 99.9, 100.1, 6*time.Minute),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, la.selectMidPrices([]*FeedData{fd}))
		})
	}
}

func TestSelectMidPrices_BookOnlyIgnoredWithoutPriceSourceMid(t *testing.T) {
	la := newMidAggregator("")
	trade := bookFeed(1, 222, 220, 221, 0, 0)
	out := la.selectMidPrices([]*FeedData{trade, bookOnlyFeed(2, 220, 221, 0)})
	require.Len(t, out, 1, "book-only feed is absent until its first trade")
	assert.Same(t, trade, out[0])
}

func feedIDs(feeds []*FeedData) []int32 {
	ids := []int32{}
	for _, fd := range feeds {
		ids = append(ids, fd.FeedID)
	}
	return ids
}

// GNO-USDT 2026-12-05: huobi book 68.88/149.89 (74% spread), last trade
// 110.91 with ~31% of the 24h volume, vs ~71.7 elsewhere.
func TestSelectMidPrices_HollowBookDroppedWhenAnotherMidUsable(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	good := bookFeed(1, 71.7, 71.64, 71.88, 0, time.Second)
	hollow := bookFeed(2, 110.91, 68.88, 149.89, 0, time.Second)
	oneSided := bookFeed(3, 110.91, 0, 149.89, 0, time.Second)
	good2 := bookFeed(4, 71.8, 71.7, 71.9, 0, time.Second)

	out := la.selectMidPrices([]*FeedData{good, hollow, oneSided, good2})

	assert.Equal(t, []int32{1, 4}, feedIDs(out))
	assert.InDelta(t, 71.76, out[0].Value, 1e-9)
	assert.InDelta(t, 71.8, out[1].Value, 1e-9)
}

func TestSelectMidPrices_HollowBookDroppedWithTwoUsableMids(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	feeds := []*FeedData{
		bookFeed(1, 100, 99.9, 100.1, 0, time.Second),
		bookFeed(2, 100, 99.8, 100.2, 0, time.Second),
		bookFeed(3, 130, 98, 101, 0, time.Second), // 3% spread
	}
	assert.Equal(t, []int32{1, 2}, feedIDs(la.selectMidPrices(feeds)))
}

func TestSelectMidPrices_HollowBookDroppedWithUsableMidAndFallback(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	feeds := []*FeedData{
		bookFeed(1, 100, 99.9, 100.1, 0, time.Second),
		{FeedID: 2, Value: 100.2, Volume: 1, Timestamp: timePtr(time.Now())}, // no book
		bookFeed(3, 130, 98, 101, 0, time.Second),                            // 3% spread
	}
	assert.Equal(t, []int32{1, 2}, feedIDs(la.selectMidPrices(feeds)))
}

// Coarse-tick KRW pairs (PEPE/SHIB/GRND-KRW): 1-tick books on most venues
// exceed MidMaxSpreadRatio, so dropping them would leave one source.
func TestSelectMidPrices_HollowBooksKeptBelowMinSources(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	good := bookFeed(1, 100, 99.9, 100.1, 0, time.Second)
	hollow := []*FeedData{
		bookFeed(2, 100, 98, 101, 0, time.Second), // 3% spread
		bookFeed(3, 100, 97, 103, 0, time.Second), // 6% spread
		bookFeed(4, 100, 0, 101, 0, time.Second),  // one-sided
	}

	out := la.selectMidPrices(append([]*FeedData{good}, hollow...))

	require.Equal(t, []int32{1, 2, 3, 4}, feedIDs(out))
	assert.True(t, out[0].FromBook)
	for i, fd := range hollow {
		assert.Same(t, fd, out[i+1], "last trade kept unchanged")
	}

	// 1 usable + 1 hollow: both kept
	out = la.selectMidPrices([]*FeedData{good, hollow[0]})
	require.Equal(t, []int32{1, 2}, feedIDs(out))
	assert.Same(t, hollow[0], out[1])
}

func TestSelectMidPrices_HollowBookKeptWithoutUsableMid(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	hollow := bookFeed(1, 100, 98, 101, 0, time.Second)
	noBook := &FeedData{FeedID: 2, Value: 100.5, Volume: 1, Timestamp: timePtr(time.Now())}

	out := la.selectMidPrices([]*FeedData{hollow, noBook})

	assert.Equal(t, []int32{1, 2}, feedIDs(out), "all books wide: last trades kept")
	assert.Same(t, hollow, out[0])
}

func TestSelectMidPrices_NonHollowFallbacksKeptNextToUsableMid(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	feeds := []*FeedData{
		bookFeed(1, 100, 99.9, 100.1, 0, time.Second),
		{FeedID: 2, Value: 100.2, Volume: 1, Timestamp: timePtr(time.Now())}, // no book (DEX/FX/no stream)
		bookFeed(3, 100.3, 99, 102, 0, 6*time.Minute),                        // stale book: stream stalled
		bookFeed(4, 100.4, 101, 100, 0, time.Second),                         // crossed: glitch
	}

	out := la.selectMidPrices(feeds)

	assert.Equal(t, []int32{1, 2, 3, 4}, feedIDs(out))
	for _, fd := range out[1:] {
		assert.False(t, fd.FromBook)
	}
}

func TestSelectMidPrices_HollowBookKeptWithoutPriceSourceMid(t *testing.T) {
	la := newMidAggregator("")
	feeds := []*FeedData{
		bookFeed(1, 71.7, 71.64, 71.88, 0, time.Second),
		bookFeed(2, 110.91, 68.88, 149.89, 0, time.Second),
	}
	assert.Equal(t, []int32{1, 2}, feedIDs(la.selectMidPrices(feeds)))
}
