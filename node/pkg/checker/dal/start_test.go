package dal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/utils/configfetch/configfetchtest"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

// fakeDal serves the feeds bundle and /v2/ws: it accepts SUBSCRIBE for its
// known symbols only and pushes an update per subscribed symbol every 20 ms.
type fakeDal struct {
	mu     sync.Mutex
	bundle string
	known  map[string]bool
	mute   bool // reply to SUBSCRIBE but push nothing
	conns  int
}

func (f *fakeDal) set(bundle string, known ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bundle = bundle
	f.known = map[string]bool{}
	for _, k := range known {
		f.known[k] = true
	}
}

func (f *fakeDal) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	f.mu.Lock()
	f.conns++
	f.mu.Unlock()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var mu sync.Mutex
	subscribed := map[string]bool{}
	go func() {
		defer cancel()
		for {
			var req struct {
				Params []string `json:"params"`
			}
			if wsjson.Read(ctx, conn, &req) != nil {
				return
			}
			f.mu.Lock()
			mu.Lock()
			for _, p := range req.Params {
				if f.known[p] {
					subscribed[p] = true
				}
			}
			mu.Unlock()
			f.mu.Unlock()
			if wsjson.Write(ctx, conn, map[string]any{"id": 1, "result": map[string]any{"subscribed": req.Params}}) != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
		f.mu.Lock()
		mute := f.mute
		f.mu.Unlock()
		if mute {
			continue
		}
		mu.Lock()
		symbols := make([]string, 0, len(subscribed))
		for s := range subscribed {
			symbols = append(symbols, s)
		}
		mu.Unlock()
		for _, s := range symbols {
			if wsjson.Write(ctx, conn, map[string]any{"event": "update", "data": map[string]any{"symbol": s}}) != nil {
				return
			}
		}
	}
}

func newFakeDal(t *testing.T, reloadInterval string) *fakeDal {
	t.Helper()
	f := &fakeDal{}
	configfetchtest.Serve(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, _ = w.Write([]byte(f.bundle))
	}))
	srv := httptest.NewServer(http.HandlerFunc(f.serveWS))
	t.Cleanup(srv.Close)
	t.Setenv("CHAIN", "mainnet")
	t.Setenv("DAL_API_KEY", "key")
	t.Setenv("DAL_CHECK_INTERVAL", "20ms")
	t.Setenv("DAL_CHECK_REST_URL", "http://127.0.0.1:1")
	t.Setenv("DAL_CHECK_WS_URL", "ws"+strings.TrimPrefix(srv.URL, "http")+"/v2/ws")
	t.Setenv("CONFIG_RELOAD_INTERVAL", reloadInterval)
	wsLastPushGauge.Reset()
	updateTimes.mu.Lock()
	clear(updateTimes.lastUpdates)
	updateTimes.mu.Unlock()
	return f
}

func startChecker(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Start(ctx)
	}()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Start did not return on cancel")
		}
	}
	t.Cleanup(stop)
	return stop
}

// wsSeries returns the symbols with a push series.
func wsSeries(t *testing.T) string {
	t.Helper()
	var out []string
	for _, s := range []string{"BTC-USDT", "ETH-USDT", "NEW-USDT"} {
		updateTimes.mu.RLock()
		_, ok := updateTimes.lastUpdates[s]
		updateTimes.mu.RUnlock()
		if ok {
			out = append(out, s)
		}
	}
	if testutil.CollectAndCount(wsLastPushGauge) != len(out) {
		return "" // between two ticks
	}
	return strings.Join(out, ",")
}

func waitSeries(t *testing.T, want string) {
	t.Helper()
	require.Eventually(t, func() bool { return wsSeries(t) == want }, 15*time.Second, 10*time.Millisecond, "want push series %s", want)
}

func TestStartRefusesEmptyBundle(t *testing.T) {
	for _, bundle := range []string{`[]`, `null`, `[{"name":"PHP-USD","offchain":true}]`} {
		newFakeDal(t, "0").set(bundle)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- Start(ctx) }()
		select {
		case err := <-errCh:
			require.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Errorf("bundle %s: Start monitors nothing without an error", bundle)
		}
		cancel()
	}
}

// An added symbol gets a push series and a removed one loses it, without a restart.
func TestReloadUpdatesWsSubscription(t *testing.T) {
	f := newFakeDal(t, "50ms")
	f.set(`[{"name":"BTC-USDT"},{"name":"ETH-USDT"}]`, "BTC-USDT", "ETH-USDT", "NEW-USDT")
	stop := startChecker(t)
	waitSeries(t, "BTC-USDT,ETH-USDT")

	f.set(`[{"name":"BTC-USDT"},{"name":"NEW-USDT"}]`, "BTC-USDT", "ETH-USDT", "NEW-USDT")
	waitSeries(t, "BTC-USDT,NEW-USDT")

	// a stopped checker leaves no aging series behind
	stop()
	require.Zero(t, testutil.CollectAndCount(wsLastPushGauge))
}

func TestSighupReloads(t *testing.T) {
	f := newFakeDal(t, "0")
	f.set(`[{"name":"BTC-USDT"},{"name":"ETH-USDT"}]`, "BTC-USDT", "ETH-USDT")
	startChecker(t)
	waitSeries(t, "BTC-USDT,ETH-USDT")

	f.set(`[{"name":"BTC-USDT"}]`, "BTC-USDT", "ETH-USDT")
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGHUP))
	waitSeries(t, "BTC-USDT")
}

// The DAL serves a new symbol later than the sentinel subscribes it.
func TestSymbolServedLaterIsSubscribed(t *testing.T) {
	orig := resubscribeInterval
	resubscribeInterval = 100 * time.Millisecond
	t.Cleanup(func() { resubscribeInterval = orig })
	const bundle = `[{"name":"BTC-USDT"},{"name":"NEW-USDT"}]`
	f := newFakeDal(t, "0")
	f.set(bundle, "BTC-USDT")
	startChecker(t)
	waitSeries(t, "BTC-USDT")

	f.set(bundle, "BTC-USDT", "NEW-USDT")
	waitSeries(t, "BTC-USDT,NEW-USDT")
}

// An open connection without pushes is replaced after the inactivity timeout:
// replies to repeated SUBSCRIBEs must not keep it alive.
func TestSilentConnectionIsReplaced(t *testing.T) {
	origResubscribe, origInactivity := resubscribeInterval, wsInactivityTimeout
	resubscribeInterval, wsInactivityTimeout = 200*time.Millisecond, time.Second
	t.Cleanup(func() { resubscribeInterval, wsInactivityTimeout = origResubscribe, origInactivity })
	f := newFakeDal(t, "0")
	f.set(`[{"name":"BTC-USDT"},{"name":"ETH-USDT"}]`, "BTC-USDT", "ETH-USDT")
	startChecker(t)
	waitSeries(t, "BTC-USDT,ETH-USDT")

	f.mu.Lock()
	f.mute = true
	start := f.conns
	f.mu.Unlock()
	// twice: the new connection is silent from its start
	require.Eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.conns >= start+2
	}, 20*time.Second, 20*time.Millisecond, "silent connection kept")
}
