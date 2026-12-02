package dal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/rs/zerolog/log"
)

func (u *UpdateTimes) Store(symbol string, time time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.lastUpdates[symbol] = time
}

// StorePush records a WebSocket push at now unless its aggregateTime (unix ms)
// is not newer than the last one seen for symbol: DAL resends the latest value
// as a snapshot on every (re)subscribe, which must not refresh a stale symbol.
// An unparsable aggregateTime still counts as a push. It reports whether the
// push was recorded.
func (u *UpdateTimes) StorePush(symbol, aggregateTime string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if agg, err := strconv.ParseInt(aggregateTime, 10, 64); err == nil {
		if last, ok := u.lastAggregates[symbol]; ok && agg <= last {
			return false
		}
		if u.lastAggregates == nil {
			u.lastAggregates = make(map[string]int64)
		}
		u.lastAggregates[symbol] = agg
	}
	u.lastUpdates[symbol] = now
	return true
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
			delete(u.lastAggregates, symbol)
			continue
		}
		wsLastPushGauge.WithLabelValues(u.api, symbol).Set(float64(updateTime.UnixMilli()) / 1e3)
	}
}

func Start(ctx context.Context) error {
	interval, err := time.ParseDuration(os.Getenv("DAL_CHECK_INTERVAL"))
	if err != nil {
		interval = DefaultDalCheckInterval
	}

	chain := os.Getenv("CHAIN")
	if chain == "" {
		return errors.New("CHAIN not found")
	}

	key := secrets.GetSecret("DAL_API_KEY")
	if key == "" {
		return errors.New("DAL_API_KEY not found")
	}

	var endpoint, wsEndpoint string
	// In-cluster gate: testnet uses the in-cluster DAL. Gate on the normalized
	// value so it keeps selecting in-cluster after a CHAIN flip baobab->kairos.
	if chain == "kairos" {
		endpoint = "http://orakl-dal.orakl.svc.cluster.local"
		wsEndpoint = "ws://orakl-dal.orakl.svc.cluster.local/ws"
	} else {
		// External host is REAL external DNS (not a served config name), so the
		// raw chain is used here unchanged: CHAIN=mainnet yields
		// dal.mainnet.orakl.network (live; the mainnet DAL runs in KakaoCloud).
		// The DAL_CHECK_* overrides below remain a seam for infra to set a
		// different host.
		endpoint = fmt.Sprintf("https://dal.%s.orakl.network", chain)
		// wss: the API key header must not cross the internet in plaintext.
		wsEndpoint = fmt.Sprintf("wss://dal.%s.orakl.network/ws", chain)
	}
	// Phase-4 infra seam: if set, these overrides win verbatim over the
	// chain-based construction above (and over the in-cluster default).
	if v := os.Getenv("DAL_CHECK_REST_URL"); v != "" {
		endpoint = v
	}
	if v := os.Getenv("DAL_CHECK_WS_URL"); v != "" {
		wsEndpoint = v
	}
	wsV2Endpoint := wsV2URL(wsEndpoint)
	if v := os.Getenv("DAL_CHECK_WS_V2_URL"); v != "" {
		wsV2Endpoint = v
	}

	configs, err := fetchConfigs()
	if err != nil {
		return err
	}
	expected := &expectedSymbols{}
	expected.set(configs)
	// Follow config reloads (the DAL reloads the same bundle) so a feed
	// removed from config is not reported missing until a restart.
	reloader := configreload.New(configfetch.FeedsPath(configChain()), len(configs), func(c Config) string { return c.Name },
		func(_ context.Context, c []Config) error {
			expected.set(c)
			return nil
		})
	go reloader.Run(ctx, configreload.Interval(), nil)

	subscription := Subscription{
		Method: "SUBSCRIBE",
		Params: buildSubscriptionParams(configs),
	}

	wsHelper, err := wss.NewWebsocketHelper(
		ctx,
		wss.WithEndpoint(wsEndpoint),
		wss.WithSubscriptions([]interface{}{subscription}),
		wss.WithRequestHeaders(map[string]string{"X-API-Key": key}),
	)
	if err != nil {
		return err
	}

	go wsHelper.Run(ctx, handleWsMessage)

	names := make([]string, len(configs))
	for i, c := range configs {
		names[i] = c.Name
	}
	wsV2Helper, err := wss.NewWebsocketHelper(
		ctx,
		wss.WithEndpoint(wsV2Endpoint),
		wss.WithSubscriptions([]interface{}{map[string]any{"id": 1, "method": "SUBSCRIBE", "params": names}}),
		wss.WithRequestHeaders(map[string]string{"X-API-Key": key}),
	)
	if err != nil {
		return err
	}
	go wsV2Helper.Run(ctx, handleWsMessageV2)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Alerts: Prometheus rules on the exported orakl_dal_check_* metrics.
	apis := []restAPI{restV1, restV2}
	restSymbols := map[string]map[string]struct{}{apiV1: {}, apiV2: {}}
	for range ticker.C {
		current := expected.get()
		for _, api := range apis {
			if err := checkDal(api, endpoint, key, current, restSymbols[api.name]); err != nil {
				restErrorsCounter.WithLabelValues(api.name).Inc()
				log.Error().Str("Player", "DalChecker").Str("api", api.name).Err(err).Msg("error in checkDal")
			}
		}
		updateTimesV1.exportLastUpdates(current)
		updateTimesV2.exportLastUpdates(current)
	}
	return nil
}

// wsV2URL derives the /v2/ws URL from the v1 /ws URL (same host and scheme).
func wsV2URL(wsV1 string) string {
	return strings.TrimSuffix(strings.TrimSuffix(wsV1, "/"), "/ws") + "/v2/ws"
}

// restAPI is one DAL REST API version probed by checkDal.
type restAPI struct {
	name  string // metric label
	fetch func(endpoint, key string) ([]OutgoingSubmissionData, error)
}

var (
	restV1 = restAPI{name: apiV1, fetch: func(endpoint, key string) ([]OutgoingSubmissionData, error) {
		return request.Request[[]OutgoingSubmissionData](
			request.WithEndpoint(endpoint+"/latest-data-feeds/all"),
			request.WithHeaders(map[string]string{"X-API-Key": key}),
			request.WithTimeout(RestTimeout),
		)
	}}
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

func buildSubscriptionParams(configs []Config) []string {
	params := make([]string, len(configs))
	for i, config := range configs {
		params[i] = "submission@" + config.Name
	}
	return params
}

// expectedSymbols is the configured (non-delisted) symbol set, replaced on
// config reload.
type expectedSymbols struct {
	mu      sync.RWMutex
	symbols map[string]struct{}
}

func (e *expectedSymbols) set(configs []Config) {
	symbols := make(map[string]struct{}, len(configs))
	for _, c := range configs {
		if slices.Contains(checker.SymbolsToBeDelisted, c.Name) {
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

func fetchConfigs() ([]Config, error) {
	return configfetch.Get[[]Config](context.Background(), configfetch.FeedsPath(configChain()))
}

func configChain() string {
	chain := os.Getenv("CHAIN")
	if chain == "" {
		log.Info().Str("Player", "Reporter").Msg("CHAIN env not set, defaulting to kairos")
		chain = "kairos"
	}
	return chain
}

func handleWsMessage(ctx context.Context, data map[string]interface{}) error {
	wsData := WsResponse{}
	jsonMarshalData, err := json.Marshal(data)
	if err != nil {
		return err
	}
	err = json.Unmarshal(jsonMarshalData, &wsData)
	if err != nil {
		return err
	}
	updateTimesV1.StorePush(wsData.Symbol, wsData.AggregateTime, time.Now())
	return nil
}

// handleWsMessageV2 handles one /v2/ws message: update events refresh the
// symbol's push time; snapshots (resent on every subscribe) never do. Replies
// are only logged: unknown symbols or an error reply.
func handleWsMessageV2(ctx context.Context, msg map[string]interface{}) error {
	switch event, _ := msg["event"].(string); event {
	case "update":
		data, _ := msg["data"].(map[string]interface{})
		symbol, _ := data["symbol"].(string)
		aggregateTime, _ := data["aggregateTime"].(string)
		if symbol != "" {
			updateTimesV2.StorePush(symbol, aggregateTime, time.Now())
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
