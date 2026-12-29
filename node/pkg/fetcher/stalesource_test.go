//nolint:all
package fetcher

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/bus"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	defHTTP = `{"url":"http://localhost","reducers":[{"function":"PARSE","args":["price"]}]}`
	defWss  = `{"type":"wss","provider":"test"}`
	defDex  = `{"type":"UniswapPool","chainId":"1"}`
)

// jobAggregator builds a runnable aggregator with one feed (ID 1, 2, ...) per
// definition and returns a function that runs Job and reports whether it
// published.
func jobAggregator(t *testing.T, freshness time.Duration, definitions ...string) (*LocalAggregator, func() bool) {
	t.Helper()
	feeds := make([]Feed, len(definitions))
	for i, definition := range definitions {
		feeds[i] = Feed{ID: int32(i + 1), Name: "feed", Definition: []byte(definition), ConfigID: 1}
	}
	mb := bus.New(100)
	published := mb.Subscribe(bus.AGGREGATOR)
	config := Config{ID: 1, Name: "TEST-USDT", FetchInterval: 2000, FeedDataFreshness: intPtr(int(freshness.Milliseconds()))}
	la := NewLocalAggregator(config, feeds, mb, &LatestFeedDataMap{FeedDataMap: map[int32]*FeedData{}}, NewLocalAggregateValueMap())
	return la, func() bool {
		la.localAggregateValueMap.Delete(la.Name)
		assert.NoError(t, la.Job(context.Background()))
		if _, ok := la.localAggregateValueMap.Get(la.Name); !ok {
			return false // set just before the publish
		}
		select {
		case <-published:
			return true
		case <-time.After(5 * time.Second): // bus delivery is asynchronous
			return assert.Fail(t, "aggregate did not reach the bus")
		}
	}
}

func setFeed(la *LocalAggregator, id int32, volume float64, age time.Duration, polled bool) {
	la.latestFeedDataMap.Mu.Lock()
	defer la.latestFeedDataMap.Mu.Unlock()
	la.latestFeedDataMap.FeedDataMap[id] = &FeedData{FeedID: id, Value: 100, Volume: volume, Timestamp: timePtr(time.Now().Add(-age)), Polled: polled}
}

// A lone HTTP source that keeps answering with the same price keeps publishing;
// a dead source stops.
func TestJob_LonePolledSource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"price": 200}`))
	}))
	defer server.Close()
	la, publishes := jobAggregator(t, time.Minute, strings.Replace(defHTTP, "http://localhost", server.URL, 1))
	fetcher := NewFetcher(la.Config, la.Feeds, la.latestFeedDataMap)

	require.NoError(t, fetcher.fetcherJob(context.Background(), nil))
	assert.True(t, publishes(), "fresh")

	setFeed(la, 1, 0, 6*time.Minute, true)
	assert.True(t, publishes(), "one circuit breaker cooldown must not stop the feed")

	setFeed(la, 1, 0, 30*time.Minute, true)
	assert.False(t, publishes(), "lone HTTP source dead for 30m is still published")
	assert.Len(t, la.feedExclusions(), 1)

	require.NoError(t, fetcher.fetcherJob(context.Background(), nil))
	assert.True(t, publishes(), "unchanged price of a source that answers again")
	assert.Empty(t, la.feedExclusions())
}

// DEX-only pairs, driven by the real heartbeat poll: an unchanged price keeps
// publishing while polls succeed and stops once they all fail.
func TestJob_DexOnlyPollsFail(t *testing.T) {
	for name, definitions := range map[string][]string{"one pool": {defDex}, "two pools": {defDex, defDex}} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("DEX_POLL_INTERVAL", "50ms") // age limit 500ms
			la, publishes := jobAggregator(t, 10*time.Millisecond, definitions...)

			var dead atomic.Bool
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			for _, feed := range la.Feeds {
				go common.HeartbeatPoll(ctx, common.GetDexPollInterval(), "Test", feed.ID, feed.Name,
					func(context.Context) (*float64, error) {
						if dead.Load() {
							return nil, errors.New("rpc down")
						}
						price := 1.5
						return &price, nil
					},
					func(fd *FeedData) { _ = la.latestFeedDataMap.SetLatestFeedData([]*FeedData{fd}) })
			}
			require.Eventually(t, publishes, 5*time.Second, 10*time.Millisecond)
			time.Sleep(time.Second)
			assert.True(t, publishes(), "quiet pool with successful polls")

			dead.Store(true)
			assert.Eventually(t, func() bool { return !publishes() }, 5*time.Second, 50*time.Millisecond,
				"DEX pair whose polls all fail is still published")
		})
	}
}

// At the default 30s poll a few missed polls are tolerated.
func TestJob_DexAgeLimitAtDefaultPoll(t *testing.T) {
	t.Setenv("DEX_POLL_INTERVAL", "")
	la, publishes := jobAggregator(t, time.Minute, defDex)
	setFeed(la, 1, 0, 4*time.Minute, false)
	assert.True(t, publishes(), "a few missed polls")
	setFeed(la, 1, 0, 6*time.Minute, false)
	assert.False(t, publishes(), "no successful poll for 6m")
}

// A lone exchange feed without trades can't be told from a dead one: it keeps
// publishing, with one warning.
func TestJob_LoneExchangeFeedKeepsPublishing(t *testing.T) {
	buf := captureLogs(t)
	la, publishes := jobAggregator(t, time.Minute, defWss)
	const warning = "only source of config has no recent update, still publishing its last value"

	setFeed(la, 1, 10, 5*time.Minute, false)
	assert.True(t, publishes())
	assert.NotContains(t, buf.String(), warning)
	for range 3 {
		setFeed(la, 1, 10, 45*time.Minute, false)
		assert.True(t, publishes())
	}
	assert.Equal(t, 1, strings.Count(buf.String(), warning))

	setFeed(la, 1, 10, 0, false)
	assert.True(t, publishes())
	setFeed(la, 1, 10, 45*time.Minute, false)
	assert.True(t, publishes())
	assert.Equal(t, 2, strings.Count(buf.String(), warning), "warns again after a recovery")
}

func TestJob_LogsQuorumTransitions(t *testing.T) {
	buf := captureLogs(t)
	la, publishes := jobAggregator(t, time.Minute, defWss, defWss)
	const below, met = "not enough feeds, config stopped publishing", "enough feeds again"

	assert.False(t, publishes())
	assert.NotContains(t, buf.String(), below, "no data yet after a start")

	// a pair that keeps crossing the quorum logs one loss and one recovery
	for range 3 {
		setFeed(la, 1, 10, 0, false)
		setFeed(la, 2, 10, 0, false)
		for range 3 {
			assert.True(t, publishes())
		}
		setFeed(la, 1, 10, 5*time.Minute, false)
		setFeed(la, 2, 10, 5*time.Minute, false)
		for range 3 {
			assert.False(t, publishes())
		}
	}
	assert.Equal(t, 1, strings.Count(buf.String(), below))
	assert.Equal(t, 1, strings.Count(buf.String(), met))

	// the unlogged loss is logged once it outlasts the interval
	la.quorumWarnedAt.Store(time.Now().Add(-QuorumWarnInterval).UnixNano())
	for range 3 {
		assert.False(t, publishes())
	}
	assert.Equal(t, 2, strings.Count(buf.String(), below))
}

// The quorum is half of the feeds rounded down: one live source of three is
// enough.
func TestJob_QuorumRoundsDown(t *testing.T) {
	la, publishes := jobAggregator(t, time.Minute, defWss, defWss, defWss)
	setFeed(la, 1, 10, 0, false)
	setFeed(la, 2, 10, 5*time.Minute, false)
	setFeed(la, 3, 10, 5*time.Minute, false)
	assert.True(t, publishes())
}

// A lone HTTP source that fails until the second probe after its circuit
// breaker opened never stops the pair, at the slowest failures.
func TestJob_LonePolledSourceRecoversAtSecondProbe(t *testing.T) {
	for _, interval := range []time.Duration{2 * time.Second, 10 * time.Second, time.Minute} {
		t.Run(interval.String(), func(t *testing.T) {
			la, publishes := jobAggregator(t, time.Minute, defHTTP)
			la.FetchInterval = int32(interval.Milliseconds())
			breakers := newCircuitBreakerMap()
			// every try times out, with the retry delay at its cap
			const request = FetcherMaxRetries * (FetcherRequestTimeout + FetcherRetryMaxDelay)

			var age time.Duration
			pass := func(d time.Duration) { // moves the clock: ages the feed and the cooldown
				age += d
				if b := breakers.breakers[1]; b != nil {
					b.openUntil = b.openUntil.Add(-d)
				}
				setFeed(la, 1, 0, age, true)
				require.True(t, publishes(), "stopped after %s", age)
			}
			for opened := 0; ; {
				pass(interval)
				if breakers.isOpen(1) {
					continue
				}
				pass(request)
				if opened == 2 {
					break // the second probe answers
				}
				if breakers.recordFailure(1, "feed") {
					opened++
				}
			}
			assert.Greater(t, age, 2*CircuitBreakerCooldown)

			setFeed(la, 1, 0, la.loneFeedMaxAge()+time.Second, true)
			assert.False(t, publishes())
		})
	}
}

// The warning is per spell as the only feed.
func TestJob_LoneFeedWarnsAgainAfterPeer(t *testing.T) {
	buf := captureLogs(t)
	la, publishes := jobAggregator(t, time.Minute, defWss, defWss)
	for i := 1; i <= 2; i++ {
		setFeed(la, 1, 10, 45*time.Minute, false)
		assert.True(t, publishes())
		assert.Equal(t, i, strings.Count(buf.String(), "only source of config has no recent update"))

		setFeed(la, 2, 10, 0, false)
		assert.True(t, publishes())
		delete(la.latestFeedDataMap.FeedDataMap, 2)
	}
}
