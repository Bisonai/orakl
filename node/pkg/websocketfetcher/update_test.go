package websocketfetcher

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/websocketchainreader"
	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingFetcher is a provider connection: it sends what the test pushes.
type recordingFetcher struct {
	feedIDs map[int32]bool
	buffer  chan *common.FeedData
	started chan struct{}
	stopped chan struct{}
}

func (f *recordingFetcher) Run(ctx context.Context) {
	close(f.started)
	<-ctx.Done()
	close(f.stopped)
}

func (f *recordingFetcher) send(id int32, value float64) {
	now := time.Now()
	f.buffer <- &common.FeedData{FeedID: id, Value: value, Volume: 1, Timestamp: &now}
}

func (f *recordingFetcher) running() bool {
	select {
	case <-f.stopped:
		return false
	default:
	}
	select {
	case <-f.started:
		return true
	default:
		return false
	}
}

type updateHarness struct {
	t     *testing.T
	app   *App
	store *nodeconfig.Store
	data  *types.LatestFeedDataMap

	mu    sync.Mutex
	built map[string][]*recordingFetcher
	fail  map[string]bool
}

func wssFeed(provider, base string) nodeconfig.FeedEntry {
	return nodeconfig.FeedEntry{
		Name:       provider + "-" + base,
		Definition: json.RawMessage(`{"type":"wss","provider":"` + provider + `","base":"` + base + `","quote":"usdt"}`),
	}
}

func poolFeed(name, chainId string) nodeconfig.FeedEntry {
	return nodeconfig.FeedEntry{Name: name, Definition: json.RawMessage(`{"type":"UniswapPool","chainId":"` + chainId + `"}`)}
}

func (h *updateHarness) set(entries ...nodeconfig.Entry) {
	h.t.Helper()
	require.NoError(h.t, h.store.Set(entries))
}

func (h *updateHarness) id(feed string) int32 {
	h.t.Helper()
	for _, c := range h.store.ConfigsWithFeeds() {
		for _, f := range c.Feeds {
			if f.Name == feed {
				return f.ID
			}
		}
	}
	h.t.Fatalf("no feed %s", feed)
	return 0
}

func (h *updateHarness) fetchers(name string) []*recordingFetcher {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*recordingFetcher(nil), h.built[name]...)
}

func (h *updateHarness) record(name string, feedIDs map[int32]bool, buffer chan *common.FeedData) *recordingFetcher {
	f := &recordingFetcher{feedIDs: feedIDs, buffer: buffer, started: make(chan struct{}), stopped: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.built[name] = append(h.built[name], f)
	return f
}

func (h *updateHarness) value(id int32) float64 {
	h.data.Mu.RLock()
	defer h.data.Mu.RUnlock()
	if fd := h.data.FeedDataMap[id]; fd != nil {
		return fd.Value
	}
	return 0
}

// newUpdateHarness starts an App with fake binance, okx and uniswap providers.
func newUpdateHarness(t *testing.T, entries ...nodeconfig.Entry) *updateHarness {
	t.Helper()
	h := &updateHarness{
		t:     t,
		store: nodeconfig.New(),
		data:  &types.LatestFeedDataMap{FeedDataMap: map[int32]*types.FeedData{}},
		built: map[string][]*recordingFetcher{},
		fail:  map[string]bool{},
	}
	h.set(entries...)

	cex := func(name string) func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error) {
		return func(_ context.Context, opts ...common.FetcherOption) (common.FetcherInterface, error) {
			if h.fail[name] {
				return nil, errors.New("injected " + name)
			}
			c := &common.FetcherConfig{}
			for _, opt := range opts {
				opt(c)
			}
			ids := map[int32]bool{}
			for _, feedIDs := range c.FeedMaps.Combined {
				for _, id := range feedIDs {
					ids[id] = true
				}
			}
			return h.record(name, ids, c.FeedDataBuffer), nil
		}
	}
	h.app = New()
	h.app.latestFeedDataMap = h.data
	h.app.config = AppConfig{
		SetFromConfig: true,
		ConfigStore:   h.store,
		BufferSize:    100,
		StoreInterval: 5 * time.Millisecond,
		CexFactories: map[string]func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error){
			"binance": cex("binance"), "okx": cex("okx"),
		},
		DexFactories: map[string]func(...common.DexFetcherOption) common.FetcherInterface{
			"uniswap": func(opts ...common.DexFetcherOption) common.FetcherInterface {
				c := &common.DexFetcherConfig{}
				for _, opt := range opts {
					opt(c)
				}
				ids := map[int32]bool{}
				for _, feed := range c.Feeds {
					ids[feed.ID] = true
				}
				return h.record("uniswap", ids, c.FeedDataBuffer)
			},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	require.NoError(t, h.app.initializeCex(ctx, h.app.config))
	h.app.chainReader = &websocketchainreader.ChainReader{}
	for name, feeds := range h.app.config.dexFeeds() {
		h.app.setProvider(h.app.newDexProvider(h.app.config, name, feeds, h.app.buffer))
	}
	h.app.Start(ctx)
	t.Cleanup(h.app.Stop)
	return h
}

// update runs a whole update, without anything to switch before Finish.
func (h *updateHarness) update() ([]string, error) {
	changed, err := h.app.BeginUpdate(context.Background(), h.store.ConfigsWithFeeds())
	if err != nil {
		return nil, err
	}
	h.app.FinishUpdate()
	return changed, nil
}

func setTakeoverTimeout(t *testing.T, d time.Duration) {
	prev, prevPerFeed := takeoverTimeout, takeoverTimeoutPerFeed
	takeoverTimeout, takeoverTimeoutPerFeed = d, 0
	t.Cleanup(func() { takeoverTimeout, takeoverTimeoutPerFeed = prev, prevPerFeed })
}

func TestUpdateWithoutChangesTouchesNothing(t *testing.T) {
	entry := nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc"), wssFeed("okx", "btc"), poolFeed("pool", "1")}}
	h := newUpdateHarness(t, entry)
	h.set(entry) // synced again, same content

	changed, err := h.update()
	require.NoError(t, err)
	assert.Empty(t, changed)
	for _, name := range []string{"binance", "okx", "uniswap"} {
		require.Len(t, h.fetchers(name), 1, name)
		assert.Eventually(t, h.fetchers(name)[0].running, time.Second, time.Millisecond, name)
	}
}

// The previous connection must keep running until the new one delivers every
// live feed they share; other providers are not touched.
func TestUpdateTakesOverBeforeStoppingPrevious(t *testing.T) {
	btc := nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc"), wssFeed("okx", "btc")}}
	eth := nodeconfig.Entry{Name: "ETH-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "eth"), wssFeed("binance", "dead")}}
	h := newUpdateHarness(t, btc, eth)
	btcID, ethID := h.id("binance-btc"), h.id("binance-eth")
	old := h.fetchers("binance")[0]
	old.send(btcID, 1)
	old.send(ethID, 1)
	require.Eventually(t, func() bool { return h.value(btcID) == 1 && h.value(ethID) == 1 }, time.Second, time.Millisecond)

	setTakeoverTimeout(t, 30*time.Second) // must not be what ends the wait
	xrp := nodeconfig.Entry{Name: "XRP-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "xrp")}}
	h.set(btc, eth, xrp)

	changed, err := h.update()
	require.NoError(t, err)
	assert.Equal(t, []string{"binance"}, changed)

	require.Eventually(t, func() bool { return len(h.fetchers("binance")) == 2 && h.fetchers("binance")[1].running() }, time.Second, time.Millisecond)
	next := h.fetchers("binance")[1]
	assert.True(t, next.feedIDs[h.id("binance-xrp")])

	next.send(btcID, 2)
	require.Eventually(t, func() bool { return h.value(btcID) == 2 }, time.Second, time.Millisecond, "data of the replacement is stored")
	time.Sleep(30 * time.Millisecond)
	assert.True(t, old.running(), "stopped before eth was taken over")
	old.send(ethID, 3)
	require.Eventually(t, func() bool { return h.value(ethID) == 3 }, time.Second, time.Millisecond, "previous connection still feeds")

	// neither the new feed nor the source that was already silent is waited for
	next.send(ethID, 4)
	require.Eventually(t, func() bool { return !old.running() }, time.Second, time.Millisecond)
	assert.True(t, next.running())
	next.send(btcID, 5)
	require.Eventually(t, func() bool { return h.value(btcID) == 5 }, time.Second, time.Millisecond, "still forwarded after the takeover")

	require.Len(t, h.fetchers("okx"), 1)
	assert.True(t, h.fetchers("okx")[0].running())
	assert.Len(t, h.fetchers("uniswap"), 1)

	h.app.Stop()
	require.Eventually(t, func() bool { return !next.running() }, time.Second, time.Millisecond, "Stop must reach replacements")
}

func TestUpdateStopsPreviousAfterTimeout(t *testing.T) {
	setTakeoverTimeout(t, 50*time.Millisecond)
	btc := nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc")}}
	h := newUpdateHarness(t, btc)
	old := h.fetchers("binance")[0]
	old.send(h.id("binance-btc"), 1)
	require.Eventually(t, func() bool { return h.value(h.id("binance-btc")) == 1 }, time.Second, time.Millisecond)

	btc.Feeds = append(btc.Feeds, wssFeed("binance", "eth"))
	h.set(btc)
	_, err := h.update()
	require.NoError(t, err)
	h.fetchers("binance")[1].send(h.id("binance-eth"), 1)
	require.Eventually(t, func() bool { return !old.running() }, time.Second, time.Millisecond)
	assert.True(t, h.fetchers("binance")[1].running())
}

func TestUpdateAddsAndRemovesProviders(t *testing.T) {
	setTakeoverTimeout(t, 20*time.Millisecond)
	h := newUpdateHarness(t, nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc"), poolFeed("pool", "1")}})
	reader := h.app.chainReader

	h.set(nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("okx", "btc")}})
	changed, err := h.update()
	require.NoError(t, err)
	assert.Equal(t, []string{"binance", "okx", "uniswap"}, changed)
	require.Eventually(t, func() bool {
		return !h.fetchers("binance")[0].running() && !h.fetchers("uniswap")[0].running() && h.fetchers("okx")[0].running()
	}, time.Second, time.Millisecond)
	assert.Same(t, reader, h.app.chainReader, "RPC connections must stay")

	h.set(nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("okx", "btc"), poolFeed("pool", "1")}})
	changed, err = h.update()
	require.NoError(t, err)
	assert.Equal(t, []string{"uniswap"}, changed)
	require.Eventually(t, func() bool { return h.fetchers("uniswap")[1].running() }, time.Second, time.Millisecond)
}

func TestUpdateErrorChangesNothing(t *testing.T) {
	setTakeoverTimeout(t, 20*time.Millisecond)
	h := newUpdateHarness(t, nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc"), wssFeed("okx", "btc")}})
	h.fail["okx"] = true
	h.set(nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "eth"), wssFeed("okx", "eth")}})
	_, err := h.update()
	require.Error(t, err)
	for _, name := range []string{"binance", "okx"} {
		assert.Eventually(t, h.fetchers(name)[0].running, time.Second, time.Millisecond, name)
	}

	// the next update applies it
	h.fail["okx"] = false
	changed, err := h.update()
	require.NoError(t, err)
	assert.Equal(t, []string{"binance", "okx"}, changed)
}

// The previous connection supplies more than bare trades: a replacement that
// does not have the volume or book yet must neither end the wait nor replace the
// stored data.
func TestTakeoverWaitsForVolumeAndBook(t *testing.T) {
	setTakeoverTimeout(t, 30*time.Second)
	entry := nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc"), wssFeed("binance", "thin")}}
	h := newUpdateHarness(t, entry)
	btc, thin := h.id("binance-btc"), h.id("binance-thin")
	now, longAgo := time.Now(), time.Now().Add(-10*time.Minute)
	old := h.fetchers("binance")[0]
	old.buffer <- &common.FeedData{FeedID: btc, Value: 1, Volume: 5, Timestamp: &now, Bid: 1, Ask: 2, BookTimestamp: &now}
	// no trade for long, kept live by its book
	old.buffer <- &common.FeedData{FeedID: thin, Value: 1, Volume: 5, Timestamp: &longAgo, Bid: 1, Ask: 2, BookTimestamp: &now}
	require.Eventually(t, func() bool { return h.value(btc) == 1 && h.value(thin) == 1 }, time.Second, time.Millisecond)

	entry.Feeds = append(entry.Feeds, wssFeed("binance", "eth"))
	h.set(entry)
	_, err := h.update()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(h.fetchers("binance")) == 2 && h.fetchers("binance")[1].running() }, time.Second, time.Millisecond)
	next := h.fetchers("binance")[1]

	later := time.Now()
	next.buffer <- &common.FeedData{FeedID: btc, Value: 2, Volume: 5, Timestamp: &later}                                             // no book
	next.buffer <- &common.FeedData{FeedID: btc, Value: 3, Timestamp: &later, Bid: 1, Ask: 2, BookTimestamp: &later}                 // no volume
	next.buffer <- &common.FeedData{FeedID: btc, Value: 4, Timestamp: &later, Bid: 1, Ask: 2, BookTimestamp: &later, BookOnly: true} // no trade
	next.buffer <- &common.FeedData{FeedID: thin, Value: 4, Timestamp: &later, Bid: 7, Ask: 8, BookTimestamp: &later, BookOnly: true}
	bid := func(id int32) float64 {
		h.data.Mu.RLock()
		defer h.data.Mu.RUnlock()
		return h.data.FeedDataMap[id].Bid
	}
	require.Eventually(t, func() bool { return bid(thin) == 7 }, time.Second, time.Millisecond)
	assert.Equal(t, 1.0, h.value(btc), "poorer data must not replace the stored one")
	time.Sleep(20 * time.Millisecond)
	assert.True(t, old.running(), "taken over without volume, book and trade")

	next.buffer <- &common.FeedData{FeedID: btc, Value: 5, Volume: 5, Timestamp: &later, Bid: 1, Ask: 2, BookTimestamp: &later}
	require.Eventually(t, func() bool { return !old.running() && h.value(btc) == 5 }, time.Second, time.Millisecond)
}

// Once the previous connection is given up, even poorer data is better than none.
func TestTakeoverTimeoutReleasesHeldData(t *testing.T) {
	setTakeoverTimeout(t, 30*time.Millisecond)
	entry := nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc")}}
	h := newUpdateHarness(t, entry)
	btc := h.id("binance-btc")
	h.fetchers("binance")[0].send(btc, 1)
	require.Eventually(t, func() bool { return h.value(btc) == 1 }, time.Second, time.Millisecond)
	entry.Feeds = append(entry.Feeds, wssFeed("binance", "eth"))
	h.set(entry)
	_, err := h.update()
	require.NoError(t, err)
	next := h.fetchers("binance")[1]
	require.Eventually(t, func() bool {
		now := time.Now()
		next.buffer <- &common.FeedData{FeedID: btc, Value: 2, Timestamp: &now} // no volume
		return h.value(btc) == 2
	}, time.Second, 5*time.Millisecond)
}

// Until Finish, also removed providers keep feeding whoever still reads them.
func TestPreviousConnectionsRunUntilFinish(t *testing.T) {
	setTakeoverTimeout(t, 20*time.Millisecond)
	h := newUpdateHarness(t, nodeconfig.Entry{Name: "X", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "x")}})
	old := h.fetchers("binance")[0]
	require.Eventually(t, old.running, time.Second, time.Millisecond)
	h.set(nodeconfig.Entry{Name: "X", Feeds: []nodeconfig.FeedEntry{wssFeed("okx", "x")}})
	_, err := h.app.BeginUpdate(context.Background(), h.store.ConfigsWithFeeds())
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)
	assert.True(t, old.running())
	assert.True(t, h.fetchers("okx")[0].running())
	h.app.FinishUpdate()
	require.Eventually(t, func() bool { return !old.running() }, time.Second, time.Millisecond)
}

// The snapshot decides, not what a config sync put into the store meanwhile.
func TestUpdateUsesSnapshot(t *testing.T) {
	setTakeoverTimeout(t, 20*time.Millisecond)
	entry := nodeconfig.Entry{Name: "X", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "x")}}
	h := newUpdateHarness(t, entry)
	snapshot := h.store.ConfigsWithFeeds()
	h.set(nodeconfig.Entry{Name: "X", Feeds: []nodeconfig.FeedEntry{wssFeed("okx", "x")}})
	changed, err := h.app.BeginUpdate(context.Background(), snapshot)
	require.NoError(t, err)
	assert.Empty(t, changed)
}

func TestStopStartAfterUpdate(t *testing.T) {
	setTakeoverTimeout(t, 20*time.Millisecond)
	a := &App{latestFeedDataMap: &types.LatestFeedDataMap{FeedDataMap: map[int32]*types.FeedData{}}, storeInterval: time.Millisecond, buffer: make(chan *common.FeedData, 10)}
	fetcher := &blockingFetcher{exits: make(chan struct{}, 4)}
	a.config = AppConfig{SetFromConfig: true, BufferSize: 10, CexFactories: map[string]func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error){
		"binance": func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error) { return fetcher, nil },
	}}
	a.Start(context.Background())
	store := nodeconfig.New()
	require.NoError(t, store.Set([]nodeconfig.Entry{{Name: "X", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "x")}}}))
	_, err := a.BeginUpdate(context.Background(), store.ConfigsWithFeeds())
	require.NoError(t, err)
	a.FinishUpdate()
	for range 2 {
		a.Stop()
		<-fetcher.exits
		a.Start(context.Background())
		time.Sleep(10 * time.Millisecond)
	}
	a.Stop()
	<-fetcher.exits
}

// A book that is too old to be waited for is still used for mid prices: a trade
// without one must not replace it before the hand-over.
func TestTakeoverKeepsUsableBook(t *testing.T) {
	setTakeoverTimeout(t, 20*time.Millisecond)
	entry := nodeconfig.Entry{Name: "X", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "x")}}
	h := newUpdateHarness(t, entry)
	id := h.id("binance-x")
	earlier := time.Now().Add(-2 * time.Minute)
	h.fetchers("binance")[0].buffer <- &common.FeedData{FeedID: id, Value: 1, Volume: 5, Timestamp: &earlier, Bid: 1, Ask: 2, BookTimestamp: &earlier}
	require.Eventually(t, func() bool { return h.value(id) == 1 }, time.Second, time.Millisecond)

	entry.Feeds = append(entry.Feeds, wssFeed("binance", "y"))
	h.set(entry)
	_, err := h.app.BeginUpdate(context.Background(), h.store.ConfigsWithFeeds())
	require.NoError(t, err)
	next := h.fetchers("binance")[1]
	now := time.Now()
	next.buffer <- &common.FeedData{FeedID: id, Value: 2, Volume: 5, Timestamp: &now}
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, 1.0, h.value(id))
	next.buffer <- &common.FeedData{FeedID: id, Value: 3, Volume: 5, Timestamp: &now, Bid: 1, Ask: 2, BookTimestamp: &now}
	require.Eventually(t, func() bool { return h.value(id) == 3 }, time.Second, time.Millisecond)
	h.app.FinishUpdate()
}

// A replacement that can't connect must not cost the working connection.
func TestReplacementWithoutDataKeepsPrevious(t *testing.T) {
	setTakeoverTimeout(t, 20*time.Millisecond)
	btc := nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc")}}
	h := newUpdateHarness(t, btc)
	id := h.id("binance-btc")
	old := h.fetchers("binance")[0]
	old.send(id, 1)
	require.Eventually(t, func() bool { return h.value(id) == 1 }, time.Second, time.Millisecond)
	btc.Feeds = append(btc.Feeds, wssFeed("binance", "eth"))
	h.set(btc)
	_, err := h.update()
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	assert.True(t, old.running())
	old.send(id, 2)
	require.Eventually(t, func() bool { return h.value(id) == 2 }, time.Second, time.Millisecond)
	h.fetchers("binance")[1].send(id, 3) // connected at last
	require.Eventually(t, func() bool { return !old.running() && h.value(id) == 3 }, time.Second, time.Millisecond)
}

// An update that was not finished leaves everything running for the next one.
func TestNextUpdateTakesOverUnfinishedOne(t *testing.T) {
	setTakeoverTimeout(t, 20*time.Millisecond)
	first := nodeconfig.Entry{Name: "X", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "x")}}
	h := newUpdateHarness(t, first)
	binance := h.fetchers("binance")[0]
	require.Eventually(t, binance.running, time.Second, time.Millisecond)
	begin := func(entry nodeconfig.Entry) {
		t.Helper()
		h.set(entry)
		_, err := h.app.BeginUpdate(context.Background(), h.store.ConfigsWithFeeds())
		require.NoError(t, err)
	}
	begin(nodeconfig.Entry{Name: "X", Feeds: []nodeconfig.FeedEntry{wssFeed("okx", "x")}})
	okx := h.fetchers("okx")[0]
	require.Eventually(t, okx.running, time.Second, time.Millisecond)

	begin(first) // reverted
	h.app.FinishUpdate()
	require.Eventually(t, func() bool { return !okx.running() }, time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.True(t, binance.running())
	assert.Len(t, h.fetchers("binance"), 1, "reconnected for nothing")
}

// A revert during an unfinished update: the first connection is the only one that
// serves the original feed, so it must stay until the newest one does.
func TestRevertKeepsFirstConnectionUntilCovered(t *testing.T) {
	setTakeoverTimeout(t, 30*time.Second)
	entry := func(quote string) nodeconfig.Entry {
		return nodeconfig.Entry{Name: "X", Feeds: []nodeconfig.FeedEntry{{Name: "f", Definition: json.RawMessage(`{"type":"wss","provider":"binance","base":"x","quote":"` + quote + `"}`)}}}
	}
	h := newUpdateHarness(t, entry("usdt"))
	id := h.id("f")
	first := h.fetchers("binance")[0]
	first.send(id, 1)
	require.Eventually(t, func() bool { return h.value(id) == 1 }, time.Second, time.Millisecond)

	h.set(entry("usdc"))
	_, err := h.app.BeginUpdate(context.Background(), h.store.ConfigsWithFeeds()) // interrupted
	require.NoError(t, err)
	h.set(entry("usdt"))
	require.Equal(t, id, h.id("f"))
	_, err = h.update()
	require.NoError(t, err)
	time.Sleep(30 * time.Millisecond)
	assert.True(t, first.running())

	built := h.fetchers("binance")
	require.Len(t, built, 3)
	built[2].send(id, 2)
	require.Eventually(t, func() bool { return !first.running() && !built[1].running() && h.value(id) == 2 }, time.Second, time.Millisecond)
	assert.True(t, built[2].running())
}

func TestStopDuringUpdateIsUnfinished(t *testing.T) {
	btc := nodeconfig.Entry{Name: "BTC-USDT", Feeds: []nodeconfig.FeedEntry{wssFeed("binance", "btc")}}
	h := newUpdateHarness(t, btc)
	btc.Feeds = append(btc.Feeds, wssFeed("binance", "eth"))
	h.set(btc)
	_, err := h.app.BeginUpdate(context.Background(), h.store.ConfigsWithFeeds())
	require.NoError(t, err)
	assert.False(t, h.app.Unfinished())
	h.app.Stop()
	assert.True(t, h.app.Unfinished())
}
