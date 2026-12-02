package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"bisonai.com/orakl/node/pkg/dal/collector"
	"bisonai.com/orakl/node/pkg/dal/history"
	"github.com/rs/zerolog/log"
)

// historyRanges are the accepted values of the range parameter.
var historyRanges = map[string]time.Duration{
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
}

const defaultHistoryRange = "24h"

// maxHistoryPoints bounds the points one request may ask for (symbols x range/step),
// e.g. /history/all?range=7d needs step=1h. A var so tests can lower it.
var maxHistoryPoints int64 = 100_000

func (s *ServerV2) AllHistoryHandler(w http.ResponseWriter, r *http.Request) {
	s.serveHistory(w, r, s.collector.Symbols(), true, false)
}

func (s *ServerV2) HistoryHandler(w http.ResponseWriter, r *http.Request) {
	symbols, err := s.parseHistorySymbols(r.PathValue("symbols"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.serveHistory(w, r, symbols, false, false)
}

// serveHistory serves the history of symbols; v2 selects the v2 body and
// error format.
func (s *ServerV2) serveHistory(w http.ResponseWriter, r *http.Request, symbols []string, all, v2 bool) {
	if s.history == nil {
		writeErrorFor(w, v2, http.StatusServiceUnavailable, codeHistoryDisabled, "history disabled")
		return
	}
	window, step, err := parseHistoryParams(r.URL.Query(), s.history.Interval(), s.history.Retention())
	if err != nil {
		writeErrorFor(w, v2, http.StatusBadRequest, codeInvalidParameter, err.Error())
		return
	}

	if points := int64(len(symbols)) * int64(window/step); points > maxHistoryPoints {
		writeErrorFor(w, v2, http.StatusBadRequest, codeInvalidParameter, fmt.Sprintf("too many points (%d symbols x %d steps), use a larger step or fewer symbols", len(symbols), window/step))
		return
	}

	key := historyCacheKey(all, symbols, window, step)
	build := s.buildHistory
	if v2 {
		key = "v2|" + key
		build = s.buildHistoryV2
	}
	body, err := s.historyCache.get(r.Context(), key, func(ctx context.Context) ([]byte, error) {
		return build(ctx, symbols, window, step)
	})
	if err != nil {
		if r.Context().Err() == nil {
			log.Error().Err(err).Msg("failed to query history")
		}
		writeErrorFor(w, v2, http.StatusInternalServerError, codeInternal, "failed to query history")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(body); err != nil {
		log.Error().Err(err).Msg("failed to write response")
	}
}

// buildHistory queries the store and encodes the /history response.
func (s *ServerV2) buildHistory(ctx context.Context, symbols []string, window, step time.Duration) ([]byte, error) {
	result, err := s.queryHistory(ctx, symbols, window, step)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// queryHistory queries the store; symbols without history in range get the
// decimals the latest-data endpoints serve.
func (s *ServerV2) queryHistory(ctx context.Context, symbols []string, window, step time.Duration) (map[string]history.Series, error) {
	result, err := s.history.Query(ctx, symbols, time.Now().Add(-window), step)
	if err != nil {
		return nil, err
	}
	for symbol, series := range result {
		// decimals as the latest-data endpoints serve them, for symbols without history in range
		if series.Decimals == "" {
			decimals, ok := s.collector.Decimals(symbol)
			if !ok { // removed by a reload during the request
				decimals = collector.DefaultDecimals
			}
			series.Decimals = decimals
			result[symbol] = series
		}
	}
	return result, nil
}

// parseHistorySymbols parses raw like /latest-data-feeds/{symbols}; unknown
// symbols are an error.
func (s *ServerV2) parseHistorySymbols(raw string) ([]string, error) {
	symbols, err := s.parseSymbols(raw)
	if err != nil {
		return nil, err
	}
	for _, symbol := range symbols {
		if _, ok := s.collector.Decimals(symbol); !ok {
			return nil, fmt.Errorf("unknown symbol: %s", symbol)
		}
	}
	return symbols, nil
}

// parseHistoryParams validates range (24h or 7d, default 24h, within
// retention) and step (a multiple of interval, default interval, at most range).
func parseHistoryParams(q url.Values, interval, retention time.Duration) (time.Duration, time.Duration, error) {
	rangeStr := q.Get("range")
	if rangeStr == "" {
		rangeStr = defaultHistoryRange
	}
	window, ok := historyRanges[rangeStr]
	if !ok {
		return 0, 0, fmt.Errorf("invalid range %q: use 24h or 7d", rangeStr)
	}
	if window > retention {
		return 0, 0, fmt.Errorf("range %s exceeds history retention %s", rangeStr, retention)
	}

	step := interval
	if stepStr := q.Get("step"); stepStr != "" {
		parsed, err := time.ParseDuration(stepStr)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid step %q", stepStr)
		}
		step = parsed
	}
	if step <= 0 || step%interval != 0 {
		return 0, 0, fmt.Errorf("step %s must be a positive multiple of %s", step, interval)
	}
	if step > window {
		return 0, 0, fmt.Errorf("step %s exceeds range %s", step, rangeStr)
	}
	return window, step, nil
}
