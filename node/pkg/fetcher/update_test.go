//nolint:all
package fetcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/bus"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/websocketfetcher"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func updateEntry(name string, freshness int, urls ...string) nodeconfig.Entry {
	interval := int32(3600000)
	e := nodeconfig.Entry{Name: name, FetchInterval: &interval, FeedDataFreshness: &freshness}
	for i, url := range urls {
		e.Feeds = append(e.Feeds, nodeconfig.FeedEntry{
			Name:       fmt.Sprintf("%s-%d", name, i),
			Definition: json.RawMessage(fmt.Sprintf(`{"url":%q}`, url)),
		})
	}
	return e
}

// newUpdateApp runs an app on entries without exchange connections.
func newUpdateApp(t *testing.T, ctx context.Context, entries ...nodeconfig.Entry) *App {
	t.Helper()
	app := New(bus.New(10))
	app.Configs = nodeconfig.New()
	require.NoError(t, app.Configs.Set(entries))
	orig := buildFetcherState
	buildFetcherState = func(a *App, _ context.Context) (*fetcherState, error) {
		state := &fetcherState{fetchers: map[int32]*Fetcher{}, localAggregators: map[int32]*LocalAggregator{}, websocketFetcher: websocketfetcher.New()}
		for _, c := range a.Configs.ConfigsWithFeeds() {
			if len(c.HTTPFeeds) > 0 {
				state.fetchers[c.ID] = NewFetcher(c.Config, c.HTTPFeeds, a.LatestFeedDataMap)
			}
			state.localAggregators[c.ID] = NewLocalAggregator(c.Config, c.Feeds, a.Bus, a.LatestFeedDataMap, a.LocalAggregateValueMap)
		}
		return state, nil
	}
	t.Cleanup(func() { buildFetcherState = orig })
	// updateEntry sources never answer: don't wait
	timeout := newHTTPFeedTimeout
	newHTTPFeedTimeout = 0
	t.Cleanup(func() { newHTTPFeedTimeout = timeout })
	require.NoError(t, app.initialize(ctx))
	require.NoError(t, app.startAll(ctx))
	t.Cleanup(func() { _ = app.stopAll(ctx) })
	return app
}

func TestUpdateRestartsOnlyChangedPairs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b, c, d := updateEntry("A", 1000, "a0"), updateEntry("B", 1000, "b0"), updateEntry("C", 1000, "c0"), updateEntry("D", 1000, "d0")
	app := newUpdateApp(t, ctx, a, b, c, d)
	ids := map[string]int32{}
	for _, config := range app.Configs.Configs() {
		ids[config.Name] = config.ID
	}
	fetchers, aggregators := app.Fetchers, app.LocalAggregators

	// same content again: optional settings are compared by value
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{updateEntry("A", 1000, "a0"), b, c, d}))
	summary, err := app.update(ctx)
	require.NoError(t, err)
	assert.Equal(t, "no changes, 4 pairs kept", summary)
	assert.Equal(t, fetchers, app.Fetchers)

	// B gets a source, C a setting, D is removed, E is new
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{a, updateEntry("B", 1000, "b0", "b1"), updateEntry("C", 2000, "c0"), updateEntry("E", 1000, "e0")}))
	summary, err = app.update(ctx)
	require.NoError(t, err)
	assert.Equal(t, "added: E; changed: B, C; removed: D; kept: 1 of 4 pairs", summary)

	assert.Same(t, fetchers[ids["A"]], app.Fetchers[ids["A"]])
	assert.Same(t, aggregators[ids["A"]], app.LocalAggregators[ids["A"]])
	assert.True(t, app.Fetchers[ids["A"]].isRunning)

	assert.NotSame(t, fetchers[ids["B"]], app.Fetchers[ids["B"]])
	assert.False(t, fetchers[ids["B"]].isRunning)
	assert.False(t, aggregators[ids["B"]].isRunning)
	assert.Len(t, app.LocalAggregators[ids["B"]].Feeds, 2)

	assert.Same(t, fetchers[ids["C"]], app.Fetchers[ids["C"]], "the setting does not concern the fetcher")
	assert.Equal(t, 2000, *app.LocalAggregators[ids["C"]].FeedDataFreshness)

	assert.False(t, fetchers[ids["D"]].isRunning)
	assert.False(t, aggregators[ids["D"]].isRunning)
	assert.Len(t, app.Fetchers, 4)
	assert.Len(t, app.LocalAggregators, 4)
	for id := range app.LocalAggregators {
		assert.True(t, app.Fetchers[id].isRunning)
		assert.True(t, app.LocalAggregators[id].isRunning)
	}
	assert.Len(t, fetchers, 4, "a loaded map must not be modified, metrics read it")
	assert.Contains(t, fetchers, ids["D"])

	// losing the last HTTP source leaves no fetcher
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{updateEntry("A", 1000)}))
	_, err = app.update(ctx)
	require.NoError(t, err)
	assert.Empty(t, app.Fetchers)
	assert.Len(t, app.LocalAggregators, 1)
}

func TestUpdateOfStoppedAppStartsIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newUpdateApp(t, ctx, updateEntry("A", 1000, "a0"))
	require.NoError(t, app.stopAll(ctx))
	summary, err := app.update(ctx)
	require.NoError(t, err)
	assert.Equal(t, "was stopped: full refresh", summary)
	for id := range app.LocalAggregators {
		assert.True(t, app.LocalAggregators[id].isRunning)
	}
	assert.True(t, app.WebsocketFetcher.Running())
}

func TestUpdateByAdminMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newUpdateApp(t, ctx, updateEntry("A", 1000, "a0"))
	msg := bus.Message{From: bus.ADMIN, To: bus.FETCHER, Content: bus.MessageContent{Command: bus.UPDATE_FETCHER_APP}, Response: make(chan bus.MessageResponse, 1)}
	app.handleMessage(ctx, msg)
	resp := <-msg.Response
	assert.True(t, resp.Success)
	assert.Equal(t, "no changes, 1 pairs kept", resp.Args["summary"])
}

// Removing a bad source must take effect even if the exchange connections can't
// be updated (or take long); pairs with a new source wait for them.
func TestUpdateAppliesRemovalsBeforeConnections(t *testing.T) {
	for _, k := range []string{"KAIA_WEBSOCKET_URL", "ETH_WEBSOCKET_URL", "BSC_WEBSOCKET_URL", "POLYGON_WEBSOCKET_URL"} {
		t.Setenv(k, "ws://127.0.0.1:1")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newUpdateApp(t, ctx, updateEntry("A", 1000, "a0", "bad"), updateEntry("B", 1000, "b0"))
	app.WebsocketFetcher.Close()
	require.NoError(t, app.WebsocketFetcher.Init(ctx, websocketfetcher.WithConfigStore(app.Configs), websocketfetcher.WithLatestFeedDataMap(app.LatestFeedDataMap),
		websocketfetcher.WithCexFactories(map[string]func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error){
			"binance": func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error) {
				return nil, errors.New("injected")
			},
		})))
	app.WebsocketFetcher.Start(ctx)

	b := updateEntry("B", 1000, "b0")
	b.Feeds = append(b.Feeds, nodeconfig.FeedEntry{Name: "binance-b", Definition: json.RawMessage(`{"type":"wss","provider":"binance","base":"b","quote":"usdt"}`)})
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{updateEntry("A", 1000, "a0"), b}))
	_, err := app.update(ctx)
	require.ErrorContains(t, err, "injected")
	configs := app.Configs.Configs()
	assert.Len(t, app.LocalAggregators[configs[0].ID].Feeds, 1)
	assert.Len(t, app.Fetchers[configs[0].ID].Feeds, 1)
	assert.Len(t, app.LocalAggregators[configs[1].ID].Feeds, 1, "keeps running as it was")
	assert.True(t, app.LocalAggregators[configs[1].ID].isRunning)
}

// The old aggregator and fetcher run until the new source has data.
func TestUpdateWaitsForNewHTTPSource(t *testing.T) {
	answer := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-answer
		_, _ = w.Write([]byte(`1.5`))
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	interval := int32(20)
	entry := func(url string) nodeconfig.Entry {
		e := updateEntry("A", 1000, url)
		e.FetchInterval = &interval
		return e
	}
	app := newUpdateApp(t, ctx, entry("http://127.0.0.1:1"))
	newHTTPFeedTimeout = 5 * time.Second
	id := app.Configs.Configs()[0].ID
	oldFetcher, oldAggregator := app.Fetchers[id], app.LocalAggregators[id]

	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{entry(srv.URL)}))
	done := make(chan error, 1)
	go func() {
		_, err := app.update(ctx)
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("switched before the new source had data")
	case <-time.After(400 * time.Millisecond):
	}
	close(answer)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("did not switch once the new source had data")
	}
	assert.False(t, oldFetcher.isRunning)
	assert.False(t, oldAggregator.isRunning)
	assert.True(t, app.Fetchers[id].isRunning)
	assert.True(t, app.LocalAggregators[id].isRunning)
	assert.NotEqual(t, oldAggregator.Feeds[0].ID, app.LocalAggregators[id].Feeds[0].ID)
}

func fastEntry(name, url string) nodeconfig.Entry {
	e := updateEntry(name, 60000, url)
	interval := int32(20)
	e.FetchInterval = &interval
	return e
}

func valueServer(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`1.5`)) }))
	t.Cleanup(srv.Close)
	return srv
}

// Every pair switches on its own, and another command ends the wait of an update.
func TestUpdateSwitchesPairsIndependentlyAndIsInterruptible(t *testing.T) {
	srv := valueServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newUpdateApp(t, ctx, fastEntry("fast", "http://127.0.0.1:1"), fastEntry("dead", "http://127.0.0.1:1"), fastEntry("gone", srv.URL))
	newHTTPFeedTimeout = time.Hour
	ids := map[string]int32{}
	for _, config := range app.Configs.Configs() {
		ids[config.Name] = config.ID
	}
	before, deadFetcher := app.LocalAggregators, app.Fetchers[ids["dead"]]
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{fastEntry("fast", srv.URL), fastEntry("dead", "http://127.0.0.1:2")}))

	send := func(command string) chan bus.MessageResponse {
		msg := bus.Message{From: bus.ADMIN, To: bus.FETCHER, Content: bus.MessageContent{Command: command}, Response: make(chan bus.MessageResponse, 1)}
		go app.handleMessage(ctx, msg)
		return msg.Response
	}
	update := send(bus.UPDATE_FETCHER_APP)
	// "fast" has its value long before the hour of "dead" is over; the value is
	// published on the bus with the pair's name
	fast := func() bool {
		_, ok := app.LocalAggregateValueMap.Get("fast")
		return ok
	}
	require.Eventually(t, fast, 5*time.Second, 10*time.Millisecond)
	select {
	case <-update:
		t.Fatal("did not wait for the other pair")
	default:
	}

	// the bad change of "dead" is reverted
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{fastEntry("fast", srv.URL), fastEntry("dead", "http://127.0.0.1:1")}))
	select {
	case resp := <-send(bus.UPDATE_FETCHER_APP):
		assert.True(t, resp.Success, resp.Args)
		assert.Equal(t, "removed: gone; kept: 2 of 2 pairs", resp.Args["summary"])
	case <-time.After(5 * time.Second):
		t.Fatal("second update blocked by the wait of the first")
	}
	first := <-update
	assert.False(t, first.Success)
	assert.Equal(t, errorSentinel.ErrFetcherUpdateSuperseded.Error(), first.Args["error"])
	assert.NotSame(t, before[ids["fast"]], app.LocalAggregators[ids["fast"]])
	assert.Same(t, before[ids["dead"]], app.LocalAggregators[ids["dead"]], "not switched")
	assert.Same(t, deadFetcher, app.Fetchers[ids["dead"]])
	assert.True(t, deadFetcher.isRunning)
	assert.NotContains(t, app.LocalAggregators, ids["gone"])
}

// A pair must not lose its price because its new multiplier pair has none yet.
func TestUpdateWaitsForNewMultiplier(t *testing.T) {
	srv := valueServer(t)
	answer := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-answer
		_, _ = w.Write([]byte(`2`))
	}))
	defer slow.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newUpdateApp(t, ctx, fastEntry("X", srv.URL))
	age := func() time.Duration {
		value, _ := app.LocalAggregateValueMap.Get("X")
		return time.Since(value.Timestamp)
	}
	require.Eventually(t, func() bool { return age() < time.Second }, 5*time.Second, 10*time.Millisecond)

	newHTTPFeedTimeout = 5 * time.Second
	multiplier := "M"
	x := fastEntry("X", srv.URL)
	x.MultiplyBy = &multiplier
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{x, fastEntry("M", slow.URL)}))
	done := make(chan error, 1)
	go func() {
		_, err := app.update(ctx)
		done <- err
	}()
	time.Sleep(1500 * time.Millisecond)
	assert.Less(t, age(), time.Second, "stopped publishing while the multiplier has no value")
	close(answer)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("did not switch once the multiplier had a value")
	}
	require.Eventually(t, func() bool { return age() < 500*time.Millisecond }, 2*time.Second, 10*time.Millisecond)
}

func TestHasPrice(t *testing.T) {
	now, old := time.Now(), time.Now().Add(-time.Hour)
	mid := Config{PriceSource: PriceSourceMid}
	book := &FeedData{BookOnly: true, Timestamp: &now, Bid: 100, Ask: 101, BookTimestamp: &now}
	wide := &FeedData{BookOnly: true, Timestamp: &now, Bid: 100, Ask: 200, BookTimestamp: &now}
	assert.True(t, hasPrice(book, mid, now))
	assert.False(t, hasPrice(book, Config{}, now), "no trade yet")
	assert.False(t, hasPrice(wide, mid, now))
	assert.True(t, hasPrice(&FeedData{Timestamp: &now}, Config{}, now))
	assert.False(t, hasPrice(&FeedData{Timestamp: &old}, Config{}, now), "left from an earlier time")
}

func TestMultiplierChanges(t *testing.T) {
	m, n := "M", "N"
	feed := func(id int32, by string) Feed {
		return Feed{ID: id, Definition: json.RawMessage(`{"multiplyBy":"` + by + `"}`)}
	}
	old := &LocalAggregator{Config: Config{MultiplyBy: &m}, Feeds: []Feed{feed(1, "A")}}
	check := func(old *LocalAggregator, c Config, feeds []Feed, wantGained, wantDropped []string) {
		t.Helper()
		gained, dropped := multiplierChanges(old, nodeconfig.ConfigFeeds{Config: c, Feeds: feeds})
		assert.ElementsMatch(t, wantGained, gained)
		assert.ElementsMatch(t, wantDropped, dropped)
	}
	check(old, Config{MultiplyBy: &m}, nil, nil, []string{"A"})
	check(old, Config{MultiplyBy: &n}, old.Feeds, []string{"N"}, []string{"M"})
	check(old, Config{MultiplyBy: &m, MultiplyByReciprocal: true}, old.Feeds, []string{"M"}, []string{"M"})
	check(old, Config{MultiplyBy: &m}, []Feed{feed(1, "A"), feed(2, "B")}, []string{"B"}, nil)
	check(nil, Config{MultiplyBy: &m}, nil, []string{"M"}, nil)
}

func TestGroupPairs(t *testing.T) {
	app := New(nil)
	pair := func(id int32, name string, newFeed bool, gained, dropped []string) *pendingPair {
		p := &pendingPair{config: nodeconfig.ConfigFeeds{Config: Config{ID: id, Name: name}}, gained: gained, dropped: dropped}
		if newFeed {
			p.config.Feeds = []Feed{{ID: 100 + id}}
		}
		return p
	}
	app.LocalAggregators = map[int32]*LocalAggregator{}
	for id, name := range map[int32]string{1: "A", 2: "B", 3: "C", 4: "D"} {
		app.LocalAggregators[id] = &LocalAggregator{Config: Config{ID: id, Name: name}}
	}
	groups := func(pairs ...*pendingPair) []string {
		var names []string
		for _, group := range app.groupPairs(pairs) {
			var members []string
			for _, p := range group.pairs {
				members = append(members, p.config.Name)
			}
			slices.Sort(members)
			names = append(names, strings.Join(members, "+"))
		}
		return names
	}
	a := pair(1, "A", true, nil, nil)
	assert.Equal(t, []string{"A", "B"}, groups(a, pair(2, "B", true, nil, nil)))
	b := pair(2, "B", false, []string{"A"}, []string{"A"}) // uses A in another way
	assert.Equal(t, []string{"A+B+C"}, groups(a, b, pair(3, "C", false, []string{"B"}, []string{"B"})))
	assert.Equal(t, []string{"A+B"}, groups(a, pair(2, "B", true, nil, []string{"A"})))
	assert.Equal(t, []string{"A", "B"}, groups(a, pair(2, "B", true, []string{"A"}, nil)), "new use: A must not wait for B")
	assert.Equal(t, []string{"A+B+C"}, groups(a, pair(2, "B", false, nil, []string{"A"}), pair(3, "C", true, []string{"B"}, []string{"B"})), "B waits because of C")
	assert.Equal(t, []string{"A+B+C"}, groups(a, pair(2, "B", false, []string{"A"}, nil), pair(3, "C", false, []string{"B"}, []string{"A"})), "A+C and B would wait for each other")
	assert.Equal(t, []string{"A", "B"}, groups(a, pair(2, "B", false, nil, []string{"A"})), "a dropped source waits for nothing")
	assert.Equal(t, []string{"B"}, groups(pair(2, "B", false, []string{"A"}, nil)), "unchanged multiplier")
	assert.Equal(t, []string{"NEW", "B"}, groups(pair(9, "NEW", true, nil, nil), pair(2, "B", false, []string{"NEW"}, nil)), "no old value to mix up")
}

// A new setting of a pair must not take its value from the pairs that use it.
func TestUpdateKeepsValueForUnchangedDependents(t *testing.T) {
	srv := valueServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newUpdateApp(t, ctx, fastEntry("RATE", srv.URL))
	has := func() bool { _, ok := app.LocalAggregateValueMap.Get("RATE"); return ok }
	require.Eventually(t, has, 5*time.Second, 10*time.Millisecond)
	entry := fastEntry("RATE", srv.URL)
	freshness := 30000
	entry.FeedDataFreshness = &freshness
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{entry}))
	summary, err := app.update(ctx)
	require.NoError(t, err)
	assert.True(t, has())
	assert.Equal(t, "changed: RATE; kept: 0 of 1 pairs", summary)
}

func TestSetAfterStopIsIgnored(t *testing.T) {
	m := NewLocalAggregateValueMap()
	ctx, cancel := context.WithCancel(context.Background())
	m.Set(ctx, "X", 1)
	cancel()
	m.Delete("X")
	m.Set(ctx, "X", 1)
	_, ok := m.Get("X")
	assert.False(t, ok)
}

// Only one command waits for its turn, so a stop can't be undone by an update
// sent before it.
func TestOneCommandWaits(t *testing.T) {
	app := New(nil)
	app.lifecycleMu.Lock()
	assert.False(t, app.lockLifecycle(), "nothing to interrupt")
	interrupted := make(chan struct{})
	app.setInterrupt(sync.OnceFunc(func() { close(interrupted) }))
	got := make(chan bool, 1)
	go func() { got <- app.lockLifecycle() }()
	<-interrupted
	assert.False(t, app.lockLifecycle(), "another command waits")
	app.setInterrupt(nil)
	app.lifecycleMu.Unlock()
	assert.True(t, <-got)
}

// A rate and the pair that uses it change direction together: no value may mix
// the old and the new.
func TestUpdateSwitchesPairWithItsMultiplier(t *testing.T) {
	answer, slowAnswer := make(chan struct{}), make(chan struct{})
	serve := func(value string, wait <-chan struct{}) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if wait != nil {
				<-wait
			}
			_, _ = w.Write([]byte(value))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rate := "RATE"
	price := fastEntry("PRICE", serve("8", nil))
	price.MultiplyBy, price.MultiplyByReciprocal = &rate, true
	app := newUpdateApp(t, ctx, price, fastEntry("RATE", serve("0.01", nil)))
	aggregates := app.Bus.Subscribe(bus.AGGREGATOR)
	newHTTPFeedTimeout = 5 * time.Second
	price.MultiplyByReciprocal = false
	// and a source slower than the rate's
	slow := fastEntry("PRICE", serve("8", slowAnswer)).Feeds[0]
	slow.Name = "slow"
	price.Feeds = append(price.Feeds, slow)
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{price, fastEntry("RATE", serve("100", answer))}))
	id := app.Configs.Configs()[0].ID

	done := make(chan error, 1)
	go func() {
		_, err := app.update(ctx)
		done <- err
	}()
	time.AfterFunc(500*time.Millisecond, func() { close(answer) })
	time.AfterFunc(1500*time.Millisecond, func() { close(slowAnswer) })
	seen := 0
	for end := time.After(3 * time.Second); ; {
		select {
		case msg := <-aggregates:
			if aggregate, ok := msg.Content.Args["value"].(*LocalAggregate); ok && aggregate.ConfigID == id {
				seen++
				assert.Equal(t, int64(800*1e8), aggregate.Value)
			}
			continue
		case <-end:
		}
		break
	}
	require.NoError(t, <-done)
	assert.Greater(t, seen, 4)
	for _, aggregator := range app.LocalAggregators {
		assert.False(t, aggregator.MultiplyByReciprocal)
	}
}

func TestDropUnreadData(t *testing.T) {
	app := New(nil)
	now, old := time.Now(), time.Now().Add(-time.Hour)
	app.LocalAggregators = map[int32]*LocalAggregator{1: {Feeds: []Feed{{ID: 1}}}}
	app.LatestFeedDataMap.FeedDataMap = map[int32]*FeedData{1: {Timestamp: &old}, 2: {Timestamp: &old}, 3: {Timestamp: &now}}
	app.dropUnreadData()
	assert.Contains(t, app.LatestFeedDataMap.FeedDataMap, int32(1), "still read")
	assert.NotContains(t, app.LatestFeedDataMap.FeedDataMap, int32(2))
	assert.Contains(t, app.LatestFeedDataMap.FeedDataMap, int32(3))
}

// A pair that starts to use a changed rate must not use its old value, also if the
// rate's new source is dead and an interrupted update already switched the rate.
func TestUpdateNewUseOfChangedMultiplier(t *testing.T) {
	srv := valueServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app := newUpdateApp(t, ctx, fastEntry("RATE", srv.URL), fastEntry("X", srv.URL))
	has := func() bool { _, ok := app.LocalAggregateValueMap.Get("RATE"); return ok }
	require.Eventually(t, has, 5*time.Second, 10*time.Millisecond)
	newHTTPFeedTimeout = 300 * time.Millisecond
	rate := "RATE"
	x := fastEntry("X", srv.URL)
	x.MultiplyBy = &rate
	require.NoError(t, app.Configs.Set([]nodeconfig.Entry{fastEntry("RATE", "http://127.0.0.1:1"), x}))
	done := make(chan error, 1)
	go func() {
		_, err := app.update(ctx)
		done <- err
	}()
	assert.True(t, has(), "kept until the switch")
	require.Eventually(t, func() bool { return !has() }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, <-done)
	assert.False(t, has())
}

func TestGroupReadyAfterMultiplierSwitch(t *testing.T) {
	app := New(nil)
	rate := &pendingPair{config: nodeconfig.ConfigFeeds{Config: Config{Name: "RATE"}}}
	user := &pendingGroup{pairs: []*pendingPair{{config: nodeconfig.ConfigFeeds{Config: Config{Name: "X"}}, gained: []string{"RATE"}}}}
	changed := map[string]*pendingPair{"RATE": rate}
	app.LocalAggregateValueMap.Set(context.Background(), "RATE", 1)
	assert.True(t, app.groupReady(user, nil), "unchanged rate")
	assert.False(t, app.groupReady(user, changed), "rate not switched")
	rate.switched = true
	assert.True(t, app.groupReady(user, changed))
	app.LocalAggregateValueMap.Delete("RATE")
	assert.False(t, app.groupReady(user, changed), "no value yet")
}
