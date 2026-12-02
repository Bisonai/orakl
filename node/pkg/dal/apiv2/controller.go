package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"bisonai.com/orakl/node/pkg/dal/collector"
	dalcommon "bisonai.com/orakl/node/pkg/dal/common"
	"bisonai.com/orakl/node/pkg/dal/history"
	"bisonai.com/orakl/node/pkg/dal/hub"
	"bisonai.com/orakl/node/pkg/dal/utils/keycache"
	"bisonai.com/orakl/node/pkg/dal/utils/keystore"
	errorsentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/utils/buildinfo"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"
)

const shutdownTimeout = 3 * time.Second

const (
	wsPingInterval = 30 * time.Second
	wsPingTimeout  = 10 * time.Second
)

func Start(ctx context.Context, opts ...ServerV2Option) error {
	config := &ServerV2Config{
		Port: "8090",
	}

	for _, opt := range opts {
		opt(config)
	}

	if config.Port == "" {
		return errorsentinel.ErrDalPortNotFound
	}

	if config.Collector == nil {
		return errorsentinel.ErrDalCollectorNotFound
	}

	if config.Hub == nil {
		return errorsentinel.ErrDalHubNotFound
	}

	if config.KeyCache == nil {
		return errorsentinel.ErrDalKeyCacheNotFound
	}

	if config.KeyStore == nil {
		return errorsentinel.ErrDalKeyStoreNotFound
	}

	l, err := net.Listen("tcp", ":"+config.Port)
	if err != nil {
		return err
	}

	wsServer := NewServer(config.Collector, config.KeyCache, config.KeyStore, config.Hub)
	wsServer.SetHistory(config.History)
	if config.WSMaxConnectionsPerKey != nil {
		wsServer.wsMaxPerKey = *config.WSMaxConnectionsPerKey
	}
	httpServer := &http.Server{
		Handler: wsServer,
		// not cancelled by ctx, so Shutdown lets in-flight requests finish
		BaseContext: func(_ net.Listener) context.Context {
			return context.WithoutCancel(ctx)
		},
	}
	// return on ctx done, so the caller can flush state (history) before exiting
	shutdownDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(shutdownDone)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Warn().Err(err).Msg("DAL server shutdown")
		}
	})
	defer stop()

	err = httpServer.Serve(l)
	if err != nil && err != http.ErrServerClosed {
		return err
	}
	// Serve returns once Shutdown starts; wait for in-flight requests to drain
	<-shutdownDone

	return nil
}

func NewServer(collector *collector.Collector, keyCache *keycache.KeyCache, keyStore *keystore.Store, hub *hub.Hub) *ServerV2 {
	s := &ServerV2{
		collector: collector,
		keyCache:  keyCache,
		keyStore:  keyStore,
		hub:       hub,

		historyCache: newHistoryCache(),
		pingInterval: wsPingInterval,
		pingTimeout:  wsPingTimeout,
		wsMaxPerKey:  DefaultWSMaxConnectionsPerKey,
		wsConns:      make(map[string]int),
	}
	serveMux := http.NewServeMux()

	serveMux.HandleFunc("/ws", s.WSHandler)

	serveMux.HandleFunc("GET /symbols", s.SymbolsHandler)
	serveMux.HandleFunc("GET /latest-data-feeds/all", s.AllLatestFeedsHandler)
	serveMux.HandleFunc("GET /latest-data-feeds/transpose/all", s.AllLatestFeedsTransposedHandler)
	serveMux.HandleFunc("GET /latest-data-feeds/transpose/{symbols}", s.TransposedLatestFeedsHandler)
	serveMux.HandleFunc("GET /latest-data-feeds/{symbols}", s.LatestFeedsHandler)
	serveMux.HandleFunc("GET /latest-data-feeds-unstrict/{symbols}", s.LatestFeedsHandlerUnstrict)
	serveMux.HandleFunc("GET /history/all", s.AllHistoryHandler)
	serveMux.HandleFunc("GET /history/{symbols}", s.HistoryHandler)

	// v2 (orakl#3075)
	serveMux.HandleFunc("/v2/ws", s.WSHandlerV2)
	serveMux.HandleFunc("GET /v2/symbols", s.SymbolsHandlerV2)
	serveMux.HandleFunc("GET /v2/latest-data-feeds", s.LatestFeedsHandlerV2)
	serveMux.HandleFunc("GET /v2/history", s.HistoryHandlerV2)

	serveMux.Handle("GET /metrics", promhttp.Handler())
	serveMux.HandleFunc("GET /version", buildinfo.HTTPHandler)
	serveMux.HandleFunc("/", s.HealthCheckHandler)

	s.mux = serveMux

	return s
}

// SetHistory sets the history store served by /history; call before serving.
func (s *ServerV2) SetHistory(h *history.Store) {
	s.history = h
}

func (s *ServerV2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// unauthenticated: health check, metrics, build info
	if r.URL.Path == "/" || r.URL.Path == "/metrics" || r.URL.Path == "/version" {
		s.mux.ServeHTTP(w, r)
		return
	}

	// v2 routes answer errors in the v2 format (orakl#3075)
	v2 := isV2Path(r.URL.Path)

	// no route: 404 whatever the key (the "/" catch-all also takes wrong methods); the key only labels the metric
	_, pattern := s.mux.Handler(r)
	if pattern == "" || pattern == "/" {
		label, ok, _ := s.checkAPIKey(r.Context(), r.Header.Get("X-API-Key"))
		if !ok {
			label = UnknownKeyLabel
		}
		writeErrorFor(w, v2, http.StatusNotFound, codeNotFound, "not found")
		observeREST(label, OtherEndpointLabel, http.StatusNotFound)
		return
	}

	isWS := r.URL.Path == "/ws" || r.URL.Path == "/v2/ws"

	label, ok, err := s.checkAPIKey(r.Context(), r.Header.Get("X-API-Key"))
	if err != nil || !ok {
		status, code, body, metricKey := http.StatusUnauthorized, codeUnauthorized, "Unauthorized", UnknownKeyLabel
		if err != nil {
			status, code, body, metricKey = http.StatusServiceUnavailable, codeKeyStoreUnavailable, "Service Unavailable", KeyStoreErrorLabel
		}
		if !isWS {
			observeREST(metricKey, endpointLabel(pattern), status)
		}
		writeErrorFor(w, v2, status, code, body)
		return
	}

	r = r.WithContext(withKeyLabel(r.Context(), label))

	// websocket traffic is tracked by the dal_websocket_* metrics
	if isWS {
		key := r.Header.Get("X-API-Key")
		if !s.acquireWS(key) {
			wsRejectedTotal.WithLabelValues(label).Inc()
			writeErrorFor(w, v2, http.StatusTooManyRequests, codeTooManyConnections, fmt.Sprintf("too many websocket connections for this API key (max %d)", s.wsMaxPerKey))
			return
		}
		// WSHandler returns when the connection ends
		defer s.releaseWS(key)
		s.mux.ServeHTTP(w, r)
		return
	}

	rec := newStatusRecorder(w)
	s.mux.ServeHTTP(rec, r)
	// ServeMux sets r.Pattern on the request it routes
	observeREST(label, endpointLabel(r.Pattern), rec.status)
}

// checkAPIKey validates key against the cache, then the key store. It returns
// the key's metric label (its description) and whether the key is valid; err
// is set when the key store could not be queried.
func (s *ServerV2) checkAPIKey(ctx context.Context, key string) (string, bool, error) {
	if key == "" {
		return "", false, nil
	}

	if description, ok := s.keyCache.Get(key); ok {
		return keyLabel(description), true, nil
	}
	if s.keyCache.IsInvalid(key) {
		return "", false, nil
	}

	description, ok, err := s.keyStore.Lookup(ctx, key)
	if err != nil {
		log.Error().Err(err).Msg("Error validating API key")
		return "", false, err
	}
	if !ok {
		s.keyCache.SetInvalid(key)
		return "", false, nil
	}

	s.keyCache.Set(key, description)
	return keyLabel(description), true, nil
}

func (s *ServerV2) WSHandler(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		log.Error().Err(err).Msg("failed to accept websocket connection")
		return
	}
	// closed by the hub on Unregister (or earlier, when it drops the client)

	label := keyLabelFrom(r.Context())

	s.hub.Register <- c
	wsConnectionsTotal.WithLabelValues(label).Inc()
	wsActiveConnections.WithLabelValues(label).Inc()

	defer func() {
		wsActiveConnections.WithLabelValues(label).Dec()
		s.hub.Unregister <- c
	}()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go keepAlive(ctx, c, s.pingInterval, s.pingTimeout)

	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) != -1 || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				log.Debug().Err(err).Msg("websocket client disconnected")
			} else {
				log.Warn().Err(err).Msg("failed to read websocket message")
			}
			return
		}

		var msg hub.Subscription
		if err := json.Unmarshal(data, &msg); err != nil {
			log.Debug().Err(err).Msg("invalid websocket message")
			_ = c.Close(websocket.StatusUnsupportedData, "invalid JSON message")
			return
		}

		if msg.Method == "SUBSCRIBE" {
			valid := s.hub.HandleSubscription(c, msg)
			wsSubscriptionsTotal.WithLabelValues(label).Add(float64(valid))
		}
	}
}

// acquireWS reserves one of key's websocket connections; false when key
// already holds wsMaxPerKey (0 = no limit).
func (s *ServerV2) acquireWS(key string) bool {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if s.wsMaxPerKey > 0 && s.wsConns[key] >= s.wsMaxPerKey {
		return false
	}
	s.wsConns[key]++
	return true
}

func (s *ServerV2) releaseWS(key string) {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	if s.wsConns[key] <= 1 {
		delete(s.wsConns, key)
		return
	}
	s.wsConns[key]--
}

// keepAlive pings c every interval and closes it when a pong does not arrive
// within timeout, so dead peers do not linger until a write fails.
func keepAlive(ctx context.Context, c *websocket.Conn, interval, timeout time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, timeout)
			err := c.Ping(pingCtx)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					log.Debug().Err(err).Msg("websocket ping failed, closing")
					_ = c.CloseNow()
				}
				return
			}
		}
	}
}

func (s *ServerV2) HealthCheckHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	w.WriteHeader(http.StatusOK)
	_, err := w.Write([]byte(buildinfo.Root("Orakl Node DAL API")))
	if err != nil {
		log.Error().Err(err).Msg("failed to write response")
	}
}

func (s *ServerV2) SymbolsHandler(w http.ResponseWriter, r *http.Request) {
	result := s.hub.SymbolList()
	sort.Strings(result)
	writeJSON(w, http.StatusOK, result)
}

func (s *ServerV2) AllLatestFeedsHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.allLatestSorted())
}

func (s *ServerV2) AllLatestFeedsTransposedHandler(w http.ResponseWriter, r *http.Request) {
	result := s.allLatestSorted()
	data := make([]*dalcommon.OutgoingSubmissionData, len(result))
	for i := range result {
		data[i] = &result[i]
	}
	writeJSON(w, http.StatusOK, transpose(data))
}

func (s *ServerV2) TransposedLatestFeedsHandler(w http.ResponseWriter, r *http.Request) {
	results, ok := s.latestFor(w, r.PathValue("symbols"), true)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, transpose(results))
}

func (s *ServerV2) LatestFeedsHandler(w http.ResponseWriter, r *http.Request) {
	results, ok := s.latestFor(w, r.PathValue("symbols"), true)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, results)
}

func (s *ServerV2) LatestFeedsHandlerUnstrict(w http.ResponseWriter, r *http.Request) {
	results, ok := s.latestFor(w, r.PathValue("symbols"), false)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, results)
}

// allLatestSorted returns the latest data of every symbol, ordered by symbol.
func (s *ServerV2) allLatestSorted() []dalcommon.OutgoingSubmissionData {
	result := s.collector.GetAllLatestData()
	sort.Slice(result, func(i, j int) bool { return result[i].Symbol < result[j].Symbol })
	return result
}

// latestFor returns the latest data of the symbols in raw, in request order. A
// symbol without data is a 404 when strict and skipped otherwise. On error it
// writes the response and returns false.
func (s *ServerV2) latestFor(w http.ResponseWriter, raw string, strict bool) ([]*dalcommon.OutgoingSubmissionData, bool) {
	symbols, err := s.parseSymbols(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}

	results := make([]*dalcommon.OutgoingSubmissionData, 0, len(symbols))
	for _, symbol := range symbols {
		result, err := s.collector.GetLatestData(symbol)
		if err != nil {
			if strict {
				writeError(w, http.StatusNotFound, "symbol not found: "+symbol)
				return nil, false
			}
			continue
		}
		results = append(results, result)
	}
	return results, true
}

// parseSymbols parses a comma-separated {BASE}-{QUOTE} list, dropping spaces,
// empty entries and duplicates. Each symbol is taken as configured if it
// matches exactly, else upper-cased.
func (s *ServerV2) parseSymbols(raw string) ([]string, error) {
	var symbols []string
	seen := map[string]bool{}
	for _, symbol := range strings.Split(strings.ReplaceAll(raw, " ", ""), ",") {
		if symbol == "" {
			continue
		}
		if !strings.Contains(symbol, "-") {
			return nil, fmt.Errorf("wrong symbol format: %s, symbol should be in {BASE}-{QUOTE} format", symbol)
		}
		if _, ok := s.collector.Decimals(symbol); !ok {
			symbol = strings.ToUpper(symbol)
		}
		if !seen[symbol] {
			seen[symbol] = true
			symbols = append(symbols, symbol)
		}
	}
	if len(symbols) == 0 {
		return nil, errors.New("invalid symbol: empty symbol")
	}
	return symbols, nil
}

func transpose(data []*dalcommon.OutgoingSubmissionData) BulkResponse {
	bulk := BulkResponse{
		Symbols:        make([]string, len(data)),
		Values:         make([]string, len(data)),
		AggregateTimes: make([]string, len(data)),
		Proofs:         make([]string, len(data)),
		FeedHashes:     make([]string, len(data)),
		Decimals:       make([]string, len(data)),
	}
	for i, d := range data {
		bulk.Symbols[i] = d.Symbol
		bulk.Values[i] = d.Value
		bulk.AggregateTimes[i] = d.AggregateTime
		bulk.Proofs[i] = d.Proof
		bulk.FeedHashes[i] = d.FeedHash
		bulk.Decimals[i] = d.Decimals
	}
	return bulk
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Error().Err(err).Msg("failed to encode response")
	}
}

// ErrorResponse is the body of every non-2xx API response.
type ErrorResponse struct {
	Error string `json:"error"`
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, ErrorResponse{Error: msg})
}
