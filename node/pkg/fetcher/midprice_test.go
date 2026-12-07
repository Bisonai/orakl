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
		"no book":      {FeedID: 1, Value: 100, Volume: 1, Timestamp: timePtr(time.Now())},
		"stale book":   bookFeed(3, 100, 99.9, 100.1, 0, 6*time.Minute), // > MidBookMaxAge
		"crossed book": bookFeed(4, 100, 101, 100, 0, 0),
	}
	for name, fd := range cases {
		t.Run(name, func(t *testing.T) {
			out := la.selectMidPrices([]*FeedData{fd})
			require.Len(t, out, 1)
			assert.Same(t, fd, out[0], "feed passes through unchanged")
			assert.False(t, out[0].FromBook)
		})
	}
	// hollow books keep their last trade on a copy marked Hollow
	hollow := map[string]*FeedData{
		"spread above 2%": bookFeed(2, 100, 98, 101, 0, 0), // 3.0%
		"one-sided book":  bookFeed(5, 100, 0, 100.1, 0, 0),
	}
	for name, fd := range hollow {
		t.Run(name, func(t *testing.T) {
			out := la.selectMidPrices([]*FeedData{fd})
			require.Len(t, out, 1)
			assert.Equal(t, fd.Value, out[0].Value)
			assert.Equal(t, fd.Timestamp, out[0].Timestamp)
			assert.False(t, out[0].FromBook)
			assert.True(t, out[0].Hollow)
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

// collectMid runs collect for a priceSource "mid" config whose feeds are
// exactly the given ones.
func collectMid(t *testing.T, priceSource string, feeds ...*FeedData) []*FeedData {
	t.Helper()
	la := newMidAggregator(priceSource)
	data := &LatestFeedDataMap{FeedDataMap: map[int32]*FeedData{}}
	for _, fd := range feeds {
		la.Feeds = append(la.Feeds, Feed{ID: fd.FeedID})
		data.FeedDataMap[fd.FeedID] = fd
	}
	la.latestFeedDataMap = data
	out, err := la.collect(context.Background())
	require.NoError(t, err)
	return out
}

func usableFeed(id int32) *FeedData { return bookFeed(id, 71.7, 71.64, 71.88, 0, time.Second) }

func TestSelectMidPrices_MarksHollowCopy(t *testing.T) {
	la := newMidAggregator(PriceSourceMid)
	src := bookFeed(1, 110.91, 68.88, 149.89, 0, time.Second)

	out := la.selectMidPrices([]*FeedData{src})

	require.Len(t, out, 1)
	assert.True(t, out[0].Hollow)
	assert.Equal(t, 110.91, out[0].Value, "keeps its last trade")
	assert.False(t, src.Hollow, "shared source entry is not mutated")
}

func TestHollowBook(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		fd   *FeedData
		want bool
	}{
		"usable":          {bookFeed(1, 100, 99.9, 100.1, 0, 0), false},
		"spread above 2%": {bookFeed(1, 100, 98, 101, 0, 0), true},
		"one-sided":       {bookFeed(1, 100, 0, 101, 0, 0), true},
		"empty":           {bookFeed(1, 100, 0, 0, 0, 0), true},
		"crossed":         {bookFeed(1, 100, 101, 100, 0, 0), false},
		"stale":           {bookFeed(1, 100, 98, 101, 0, 6*time.Minute), false},
		"no book":         {&FeedData{FeedID: 1, Value: 100, Volume: 1, Timestamp: timePtr(now)}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, c.want, hollowBook(c.fd, now))
		})
	}
}

// GNO-USDT 2026-12-05: huobi book 68.88/149.89 (74% spread), last trade
// 110.91 with ~31% of the 24h volume, vs ~71.7 elsewhere.
func TestCollect_HollowBookDroppedWhenOthersSuffice(t *testing.T) {
	out := collectMid(t, PriceSourceMid,
		usableFeed(1),
		bookFeed(2, 110.91, 68.88, 149.89, 0, time.Second),
		usableFeed(3),
		bookFeed(4, 110.91, 0, 149.89, 0, time.Second), // one-sided
	)
	assert.ElementsMatch(t, []int32{1, 3}, feedIDs(out))
}

func TestCollect_HollowBookDroppedWithUsableMidAndFallback(t *testing.T) {
	out := collectMid(t, PriceSourceMid,
		usableFeed(1),
		&FeedData{FeedID: 2, Value: 71.8, Volume: 1, Timestamp: timePtr(time.Now())}, // no book
		bookFeed(3, 110.91, 68.88, 149.89, 0, time.Second),
	)
	assert.ElementsMatch(t, []int32{1, 2}, feedIDs(out))
}

// PEPE-KRW 2026-12-05: only upbit's book is usable, bithumb/korbit/coinone
// books are 1 tick (~2.5%) wide.
func TestCollect_HollowBooksKeptBelowMinSources(t *testing.T) {
	out := collectMid(t, PriceSourceMid,
		usableFeed(1),
		bookFeed(2, 72, 71, 73, 0, time.Second),
		bookFeed(3, 72, 70, 74.5, 0, time.Second),
		bookFeed(4, 72, 0, 73, 0, time.Second),
	)
	assert.ElementsMatch(t, []int32{1, 2, 3, 4}, feedIDs(out))

	out = collectMid(t, PriceSourceMid, usableFeed(1), bookFeed(2, 72, 71, 73, 0, time.Second))
	assert.ElementsMatch(t, []int32{1, 2}, feedIDs(out))
}

// Dropping must not push the config below the Job quorum (half its feeds).
func TestCollect_HollowBooksKeptBelowQuorum(t *testing.T) {
	feeds := []*FeedData{
		usableFeed(1),
		&FeedData{FeedID: 2, Value: 71.8, Volume: 1, Timestamp: timePtr(time.Now())},
	}
	for id := int32(3); id <= 8; id++ {
		feeds = append(feeds, bookFeed(id, 72, 71, 73, 0, time.Second))
	}
	out := collectMid(t, PriceSourceMid, feeds...)
	assert.Len(t, out, 8, "2 others < quorum 4: hollow feeds kept")

	out = collectMid(t, PriceSourceMid,
		usableFeed(1), usableFeed(2), usableFeed(3),
		bookFeed(4, 72, 71, 73, 0, time.Second),
		bookFeed(5, 72, 71, 73, 0, time.Second),
		bookFeed(6, 72, 71, 73, 0, time.Second),
	)
	assert.ElementsMatch(t, []int32{1, 2, 3}, feedIDs(out), "3 others = quorum 3: dropped")
}

// The floor counts feeds left after the stale filter, not before it.
func TestCollect_HollowBookKeptWhenOtherFeedIsStale(t *testing.T) {
	out := collectMid(t, PriceSourceMid,
		usableFeed(1),
		&FeedData{FeedID: 2, Value: 71.8, Volume: 1, Timestamp: timePtr(time.Now().Add(-3 * time.Minute))}, // stale trade
		bookFeed(3, 72, 71, 73, 0, time.Second),
	)
	assert.ElementsMatch(t, []int32{1, 3}, feedIDs(out))
}

func TestCollect_HollowBookKeptWithoutUsableMid(t *testing.T) {
	out := collectMid(t, PriceSourceMid,
		bookFeed(1, 100, 98, 101, 0, time.Second),
		&FeedData{FeedID: 2, Value: 100.5, Volume: 1, Timestamp: timePtr(time.Now())},
		&FeedData{FeedID: 3, Value: 100.4, Volume: 1, Timestamp: timePtr(time.Now())},
	)
	assert.ElementsMatch(t, []int32{1, 2, 3}, feedIDs(out), "all books wide: last trades kept")
}

func TestCollect_NonHollowFallbacksKeptNextToUsableMid(t *testing.T) {
	out := collectMid(t, PriceSourceMid,
		bookFeed(1, 100, 99.9, 100.1, 0, time.Second),
		&FeedData{FeedID: 2, Value: 100.2, Volume: 1, Timestamp: timePtr(time.Now())}, // no book (DEX/FX/no stream)
		bookFeed(3, 100.3, 99, 102, 0, 6*time.Minute),                                 // stale book: stream stalled
		bookFeed(4, 100.4, 101, 100, 0, time.Second),                                  // crossed: glitch
	)
	assert.ElementsMatch(t, []int32{1, 2, 3, 4}, feedIDs(out))
}

func TestCollect_HollowBookKeptWithoutPriceSourceMid(t *testing.T) {
	out := collectMid(t, "",
		usableFeed(1), usableFeed(2),
		bookFeed(3, 110.91, 68.88, 149.89, 0, time.Second),
	)
	assert.ElementsMatch(t, []int32{1, 2, 3}, feedIDs(out))
	for _, fd := range out {
		assert.False(t, fd.Hollow)
	}
}

func TestHollowFeedLog_TracksTransitions(t *testing.T) {
	var l hollowFeedLog
	a, b := &FeedData{FeedID: 1}, &FeedData{FeedID: 2}

	l.note("X", []*FeedData{a}, []*FeedData{b})
	assert.Equal(t, map[int32]bool{1: true}, l.dropped)

	l.note("X", nil, []*FeedData{b}) // a absent (e.g. stale): keeps its mark
	assert.Equal(t, map[int32]bool{1: true}, l.dropped)

	l.note("X", nil, []*FeedData{a, b})
	assert.Empty(t, l.dropped)
}

func TestHollowFeedLog_RateLimitsFlips(t *testing.T) {
	var l hollowFeedLog
	now := time.Now()

	assert.True(t, l.shouldLog(1, now))
	assert.False(t, l.shouldLog(1, now.Add(200*time.Millisecond)))
	assert.False(t, l.shouldLog(1, now.Add(400*time.Millisecond)))
	assert.True(t, l.shouldLog(2, now), "per feed")
	assert.True(t, l.shouldLog(1, now.Add(hollowLogInterval)))
	assert.Equal(t, 2, l.takeFlips(1))
	assert.Equal(t, 0, l.takeFlips(1))

	// state still flips every round even when the line is suppressed
	a := &FeedData{FeedID: 3}
	for range 5 {
		l.note("X", []*FeedData{a}, nil)
		assert.True(t, l.dropped[3])
		l.note("X", nil, []*FeedData{a})
		assert.False(t, l.dropped[3])
	}
	assert.Equal(t, 9, l.flips[3], "first change logged, 9 suppressed")
}
