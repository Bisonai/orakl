package dal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/checker"
	"bisonai.com/orakl/node/pkg/secrets"
	"bisonai.com/orakl/node/pkg/utils/configfetch"
	"bisonai.com/orakl/node/pkg/utils/configreload"
	"bisonai.com/orakl/node/pkg/utils/request"
	"bisonai.com/orakl/node/pkg/wss"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
)

// CheckerName labels orakl_sentinel_checker_failures_total.
const CheckerName = "dal"

// hup is registered once at process start, so SIGHUP is never fatal and a
// restarted checker keeps receiving it.
var hup = configreload.NotifyHUP()

func (u *UpdateTimes) Store(symbol string, time time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastUpdates[symbol] = time
}

// exportLastUpdates publishes the last WebSocket push time per expected
// symbol. A symbol that is no longer expected (removed from config on reload,
// or delisted) is dropped together with its series, so its frozen push time
// does not keep the WS staleness alert firing.
func (u *UpdateTimes) exportLastUpdates(expected map[string]struct{}) {
	u.mu.Lock()
	defer u.mu.Unlock()

	for symbol, updateTime := range u.lastUpdates {
		if _, ok := expected[symbol]; !ok {
			wsLastPushGauge.DeleteLabelValues(u.api, symbol)
			delete(u.lastUpdates, symbol)
			continue
		}
		wsLastPushGauge.WithLabelValues(u.api, symbol).Set(float64(updateTime.UnixMilli()) / 1e3)
	}
}

func Start(ctx context.Context) error {
	interval := checker.Interval("DAL_CHECK_INTERVAL", DefaultDalCheckInterval)

	chain := os.Getenv("CHAIN")
	if chain == "" {
		return fmt.Errorf("%w: CHAIN not found", checker.ErrConfig)
	}

	key := secrets.GetSecret("DAL_API_KEY")
	if key == "" {
		return fmt.Errorf("%w: DAL_API_KEY not found", checker.ErrConfig)
	}

	var endpoint, wsEndpoint string
	// In-cluster gate: testnet uses the in-cluster DAL. Gate on the normalized
	// value so it keeps selecting in-cluster after a CHAIN flip baobab->kairos.
	if chain == "kairos" {
		endpoint = "http://orakl-dal.orakl.svc.cluster.local"
		wsEndpoint = "ws://orakl-dal.orakl.svc.cluster.local/v2/ws"
	} else {
		// External host is REAL external DNS (not a served config name), so the
		// raw chain is used here unchanged: CHAIN=mainnet yields
		// dal.mainnet.orakl.network (live; the mainnet DAL runs in KakaoCloud).
		// The DAL_CHECK_* overrides below remain a seam for infra to set a
		// different host.
		endpoint = fmt.Sprintf("https://dal.%s.orakl.network", chain)
		// wss: the API key header must not cross the internet in plaintext.
		wsEndpoint = fmt.Sprintf("wss://dal.%s.orakl.network/v2/ws", chain)
	}
	// Phase-4 infra seam: if set, these overrides win verbatim over the
	// chain-based construction above (and over the in-cluster default).
	if v := os.Getenv("DAL_CHECK_REST_URL"); v != "" {
		endpoint = v
	}
	if v := os.Getenv("DAL_CHECK_WS_URL"); v != "" {
		// a v1-style .../ws value (older configs) means the same host's /v2/ws
		wsEndpoint = wsV2URL(v)
	}

	// Export 0 before the first success, so a checker that cannot start counts
	// as unable to read the DAL.
	restLastSuccessGauge.WithLabelValues(apiV2)
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup // config reloader and WebSocket
	defer func() {
		cancel()
		wg.Wait()
		resetSeries()
	}()

	configs, err := fetchConfigs()
	if err != nil {
		return err
	}
	expected := &expectedSymbols{}
	expected.set(configs)
	if len(expected.get()) == 0 {
		return errors.New("feeds bundle has no feed to check")
	}
	// Follow config reloads (the DAL reloads the same bundle) so a feed
	// removed from config is not reported missing until a restart.
	reloader := configreload.New(configfetch.FeedsPath(configChain()), len(configs), func(c Config) string { return c.Name },
		func(_ context.Context, c []Config) error {
			expected.set(c)
			return nil
		}).Keep(configfetch.IsOnchain[Config])
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = checker.Run(ctx, CheckerName, func(ctx context.Context) error {
			reloader.Run(ctx, configreload.Interval(), hup)
			return nil
		})
	}()

	ws := &wsCheck{endpoint: wsEndpoint, key: key, wg: &wg}
	if err := ws.follow(ctx, expected.get()); err != nil {
		return err
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Alerts: Prometheus rules on the exported orakl_dal_check_* metrics.
	restSymbols := map[string]struct{}{}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		current := expected.get()
		if err := ws.follow(ctx, current); err != nil {
			return err
		}
		if err := checkDal(restV2, endpoint, key, current, restSymbols); err != nil {
			restErrorsCounter.WithLabelValues(restV2.name).Inc()
			log.Error().Str("Player", "DalChecker").Err(err).Msg("error in checkDal")
		}
		updateTimes.exportLastUpdates(current)
	}
}

// resetSeries drops what a stopped checker no longer updates, so it reads as
// "DAL not checked" (last success ages) and not as every feed being stale.
// Push times stay in updateTimes and are exported again after a restart.
func resetSeries() {
	for _, g := range []*prometheus.GaugeVec{restAggregateTimestampGauge, restDurationGauge, restEmptyFeedsGauge, restMissingFeedsGauge, wsLastPushGauge} {
		g.Reset()
	}
}

// wsCheck is the WebSocket subscription to the expected symbols.
type wsCheck struct {
	endpoint, key string
	wg            *sync.WaitGroup

	symbols      []string
	helper       *wss.WebsocketHelper
	stop         context.CancelFunc
	subscribedAt time.Time
}

// follow reconnects with a new subscription when the expected symbols changed.
// Otherwise it subscribes silent symbols again every resubscribeInterval: the
// DAL ignores symbols it does not serve yet, e.g. when it reloads the config
// later than the sentinel. If all are silent it sends nothing: the reply would
// count as activity and keep a dead connection from the inactivity reconnect
// (which subscribes everything again).
func (w *wsCheck) follow(ctx context.Context, expected map[string]struct{}) error {
	symbols := slices.Sorted(maps.Keys(expected))
	if slices.Equal(symbols, w.symbols) {
		if time.Since(w.subscribedAt) < resubscribeInterval {
			return nil
		}
		w.subscribedAt = time.Now()
		if silent := updateTimes.silent(symbols, resubscribeInterval); len(silent) > 0 && len(silent) < len(symbols) {
			writeCtx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
			defer cancel()
			if err := w.helper.Write(writeCtx, subscribeMsg(silent)); err != nil {
				log.Warn().Str("Player", "DalChecker").Err(err).Msg("failed to resubscribe silent symbols")
			}
		}
		return nil
	}

	helper, err := wss.NewWebsocketHelper(
		ctx,
		wss.WithEndpoint(w.endpoint),
		wss.WithSubscriptions([]interface{}{subscribeMsg(symbols)}),
		wss.WithRequestHeaders(map[string]string{"X-API-Key": w.key}),
		wss.WithInactivityTimeout(wsInactivityTimeout),
	)
	if err != nil {
		return err
	}
	if w.stop != nil {
		w.stop()
	}
	wsCtx, stop := context.WithCancel(ctx)
	w.symbols, w.helper, w.stop, w.subscribedAt = symbols, helper, stop, time.Now()
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		_ = checker.Run(wsCtx, CheckerName, func(ctx context.Context) error {
			helper.Run(ctx, func(ctx context.Context, msg map[string]interface{}) error {
				return checker.Safe(CheckerName, func() error { return handleWsMessageV2(ctx, msg) })()
			})
			return nil
		})
	}()
	return nil
}

func subscribeMsg(symbols []string) map[string]any {
	return map[string]any{"id": 1, "method": "SUBSCRIBE", "params": symbols}
}

// silent returns the symbols without a push in the last d.
func (u *UpdateTimes) silent(symbols []string, d time.Duration) []string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	var out []string
	for _, s := range symbols {
		if time.Since(u.lastUpdates[s]) > d {
			out = append(out, s)
		}
	}
	return out
}

// wsV2URL returns the /v2/ws URL for a DAL WebSocket URL ending in /v2/ws or
// the old /ws (same host and scheme).
func wsV2URL(ws string) string {
	ws = strings.TrimSuffix(ws, "/")
	if strings.HasSuffix(ws, "/v2/ws") {
		return ws
	}
	return strings.TrimSuffix(ws, "/ws") + "/v2/ws"
}

// restAPI is one DAL REST API version probed by checkDal.
type restAPI struct {
	name  string // metric label
	fetch func(endpoint, key string) ([]OutgoingSubmissionData, error)
}

var (
	restV2 = restAPI{name: apiV2, fetch: func(endpoint, key string) ([]OutgoingSubmissionData, error) {
		resp, err := request.Request[feedsResponseV2](
			request.WithEndpoint(endpoint+"/v2/feeds"),
			request.WithHeaders(map[string]string{"X-API-Key": key}),
			request.WithTimeout(RestTimeout),
		)
		if err != nil {
			return nil, err
		}
		out := make([]OutgoingSubmissionData, len(resp.Data))
		for i, f := range resp.Data {
			out[i] = OutgoingSubmissionData{Symbol: f.Symbol, Value: f.Value, AggregateTime: f.AggregateTime, Proof: f.Proof, FeedHash: f.FeedHash}
			if f.Decimals != nil { // missing decimals counts as an empty field
				out[i].Decimals = strconv.Itoa(*f.Decimals)
			}
		}
		return out, nil
	}}
)

// expectedSymbols is the configured (non-delisted) symbol set, replaced on
// config reload.
type expectedSymbols struct {
	mu      sync.RWMutex
	symbols map[string]struct{}
}

func (e *expectedSymbols) set(configs []Config) {
	symbols := make(map[string]struct{}, len(configs))
	for _, c := range configs {
		if c.Offchain || slices.Contains(checker.SymbolsToBeDelisted, c.Name) {
			continue
		}
		symbols[c.Name] = struct{}{}
	}
	e.mu.Lock()
	e.symbols = symbols
	e.mu.Unlock()
}

// get returns the current set; callers must not modify it.
func (e *expectedSymbols) get() map[string]struct{} {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.symbols
}

// checkDal exports the aggregate time of every DAL REST entry and the number
// of expected (configured) symbols missing from the response. restSymbols
// holds the symbols exported so far. A configured symbol that is not served
// keeps its last series so staleness alerts fire; only symbols that are
// neither served nor configured are dropped. A response without any valid
// feed is a failed check and leaves the series untouched.
func checkDal(api restAPI, endpoint string, key string, expected map[string]struct{}, restSymbols map[string]struct{}) error {
	now := time.Now()
	resp, err := api.fetch(endpoint, key)
	restDurationGauge.WithLabelValues(api.name).Set(time.Since(now).Seconds())
	if err != nil {
		return err
	}

	seen := map[string]struct{}{}
	empty := 0
	for _, data := range resp {
		if slices.Contains(checker.SymbolsToBeDelisted, data.Symbol) {
			continue
		}
		if isDataEmpty(&data) {
			log.Debug().Str("Player", "DalChecker").Any("data", data).Msg("data is empty")
			empty++
		}
		if data.Symbol == "" {
			continue
		}

		rawTimestamp, err := strconv.ParseInt(data.AggregateTime, 10, 64)
		if err != nil {
			log.Error().Str("Player", "DalChecker").Err(err).Msg("failed to convert timestamp string to int64")
			continue
		}
		log.Debug().Str("Player", "DalChecker").Str("symbol", data.Symbol).Dur("offset", time.Since(time.UnixMilli(rawTimestamp))).Msg("DAL price check")

		restAggregateTimestampGauge.WithLabelValues(api.name, data.Symbol).Set(float64(rawTimestamp) / 1e3)
		seen[data.Symbol] = struct{}{}
	}

	var missing []string
	for symbol := range expected {
		if _, ok := seen[symbol]; !ok {
			missing = append(missing, symbol)
		}
	}
	restMissingFeedsGauge.WithLabelValues(api.name).Set(float64(len(missing)))
	if len(missing) > 0 {
		slices.Sort(missing)
		log.Warn().Str("Player", "DalChecker").Str("api", api.name).Int("count", len(missing)).Str("symbols", strings.Join(missing, ",")).Msg("configured feeds missing from DAL REST response or with invalid aggregateTime")
	}

	restEmptyFeedsGauge.WithLabelValues(api.name).Set(float64(empty))
	if len(seen) == 0 {
		// Failed check: keep all series as they are.
		return fmt.Errorf("DAL REST response has no valid feeds (%d entries)", len(resp))
	}

	for symbol := range restSymbols {
		if _, ok := seen[symbol]; ok {
			continue
		}
		if _, ok := expected[symbol]; ok {
			continue
		}
		restAggregateTimestampGauge.DeleteLabelValues(api.name, symbol)
		delete(restSymbols, symbol)
	}
	for symbol := range seen {
		restSymbols[symbol] = struct{}{}
	}

	restLastSuccessGauge.WithLabelValues(api.name).Set(float64(time.Now().Unix()))
	return nil
}

func isDataEmpty(data *OutgoingSubmissionData) bool {
	return data.Symbol == "" || data.Value == "" || data.AggregateTime == "" || data.Proof == "" || data.FeedHash == "" || data.Decimals == ""
}

// fetchConfigs returns the bundle's configs the DAL serves (not offchain).
func fetchConfigs() ([]Config, error) {
	configs, err := configfetch.Get[[]Config](context.Background(), configfetch.FeedsPath(configChain()))
	if err != nil {
		return nil, err
	}
	return configfetch.Onchain(configs), nil
}

func configChain() string {
	chain := os.Getenv("CHAIN")
	if chain == "" {
		log.Info().Str("Player", "Reporter").Msg("CHAIN env not set, defaulting to kairos")
		chain = "kairos"
	}
	return chain
}

// handleWsMessageV2 handles one /v2/ws message: update events refresh the
// symbol's push time; snapshots (resent on every subscribe) never do, so a
// reconnect cannot make a stale symbol look fresh. Replies
// are only logged: unknown symbols or an error reply.
func handleWsMessageV2(ctx context.Context, msg map[string]interface{}) error {
	switch event, _ := msg["event"].(string); event {
	case "update":
		data, _ := msg["data"].(map[string]interface{})
		symbol, _ := data["symbol"].(string)
		if symbol != "" {
			updateTimes.Store(symbol, time.Now())
		}
	case "snapshot":
	default:
		if e, ok := msg["error"]; ok {
			log.Warn().Str("Player", "DalChecker").Any("error", e).Msg("DAL /v2/ws error reply")
		} else if result, ok := msg["result"].(map[string]interface{}); ok {
			if invalid, _ := result["invalid"].([]interface{}); len(invalid) > 0 {
				log.Warn().Str("Player", "DalChecker").Any("invalid", invalid).Msg("DAL /v2/ws does not serve subscribed symbols")
			}
		}
	}
	return nil
}
