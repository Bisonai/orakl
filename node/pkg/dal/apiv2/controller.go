package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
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

// Vars so tests can lower them.
var (
	readHeaderTimeout = 10 * time.Second
	// readTimeout bounds headers and body: an announced body that never arrives
	// would hold the connection. It does not bound the handler (net/http clears
	// the read deadline once the body is read).
	readTimeout = 30 * time.Second
	// idleTimeout must exceed the upstream keep-alive of the reverse proxy in
	// front (defaults range from about 1 to 10+ min), else a request can hit a
	// connection being closed.
	idleTimeout = 3 * time.Minute
	// writeStallTimeout closes a connection whose client accepts no data for
	// this long during a write. The kernel reports progress in steps of up to a
	// third of the send buffer (~1 MB), so a slow link needs a generous value.
	writeStallTimeout = 2 * time.Minute
)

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
		// no WriteTimeout: responses may be slow, writeStallLimiter bounds them.
		// /v2/ws is unaffected, a hijacked connection has its deadlines cleared.
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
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

	err = httpServer.Serve(writeStallLimiter{l})
	if err != nil && err != http.ErrServerClosed {
		return err
	}
	// Serve returns once Shutdown starts; wait for in-flight requests to drain
	<-shutdownDone

	return nil
}

// writeStallLimiter applies writeStallTimeout to the connections it accepts.
type writeStallLimiter struct{ net.Listener }

func (l writeStallLimiter) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return stallLimitedConn{conn}, nil
}

type stallLimitedConn struct{ net.Conn }

// Write fails once the client accepts nothing for writeStallTimeout; a slow
// write that still progresses goes on.
func (c stallLimitedConn) Write(p []byte) (int, error) {
	for written := 0; ; {
		if err := c.SetWriteDeadline(time.Now().Add(writeStallTimeout)); err != nil {
			return written, err
		}
		n, err := c.Conn.Write(p[written:])
		written += n
		if n == 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			return written, err
		}
	}
}

// CloseWrite is used by net/http, so a client can still read an error reply.
func (c stallLimitedConn) CloseWrite() error {
	if tcp, ok := c.Conn.(*net.TCPConn); ok {
		return tcp.CloseWrite()
	}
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

	// v2 (orakl#3075)
	serveMux.HandleFunc("/v2/ws", s.WSHandlerV2)
	serveMux.HandleFunc("GET /v2/symbols", s.SymbolsHandlerV2)
	serveMux.HandleFunc("GET /v2/feeds", s.LatestFeedsHandlerV2)
	serveMux.HandleFunc("GET /v2/feeds/history", s.HistoryHandlerV2)

	serveMux.Handle("GET /metrics", promhttp.Handler())
	serveMux.HandleFunc("GET /version", buildinfo.HTTPHandler)
	serveMux.HandleFunc("/", s.HealthCheckHandler)

	s.mux = serveMux

	return s
}

// SetHistory sets the history store served by /v2/feeds/history; call before serving.
func (s *ServerV2) SetHistory(h *history.Store) {
	s.history = h
}

func (s *ServerV2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// unauthenticated: health check, metrics, build info
	if r.URL.Path == "/" || r.URL.Path == "/metrics" || r.URL.Path == "/version" {
		s.mux.ServeHTTP(w, r)
		return
	}

	start := time.Now()

	// no route: 404 whatever the key (the "/" catch-all also takes wrong methods); the key only labels the metric
	_, pattern := s.mux.Handler(r)
	if pattern == "" || pattern == "/" {
		label, ok, _ := s.checkAPIKey(r.Context(), r.Header.Get("X-API-Key"))
		if !ok {
			label = UnknownKeyLabel
		}
		writeErrorV2(w, http.StatusNotFound, codeNotFound, "not found", nil)
		observeREST(label, OtherEndpointLabel, http.StatusNotFound, start)
		return
	}

	isWS := r.URL.Path == "/v2/ws"

	label, ok, err := s.checkAPIKey(r.Context(), r.Header.Get("X-API-Key"))
	if err != nil || !ok {
		status, code, body, metricKey := http.StatusUnauthorized, codeUnauthorized, "Unauthorized", UnknownKeyLabel
		reason := reasonUnauthorized
		if err != nil {
			status, code, body, metricKey = http.StatusServiceUnavailable, codeKeyStoreUnavailable, "Service Unavailable", KeyStoreErrorLabel
			reason = reasonKeyStoreError
		}
		writeErrorV2(w, status, code, body, nil)
		if isWS {
			wsHandshakeFailuresTotal.WithLabelValues(reason).Inc()
		} else {
			observeREST(metricKey, endpointLabel(pattern), status, start)
		}
		return
	}

	r = r.WithContext(withKeyLabel(r.Context(), label))

	// websocket traffic is tracked by the dal_websocket_* metrics
	if isWS {
		key := r.Header.Get("X-API-Key")
		if !s.acquireWS(key) {
			wsRejectedTotal.WithLabelValues(label).Inc()
			writeErrorV2(w, http.StatusTooManyRequests, codeTooManyConnections, fmt.Sprintf("too many websocket connections for this API key (max %d)", s.wsMaxPerKey), nil)
			return
		}
		// WSHandlerV2 returns when the connection ends
		defer s.releaseWS(key)
		s.mux.ServeHTTP(w, r)
		return
	}

	rec := newStatusRecorder(w)
	s.mux.ServeHTTP(rec, r)
	// ServeMux sets r.Pattern on the request it routes
	observeREST(label, endpointLabel(r.Pattern), rec.status, start)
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

// allLatestSorted returns the latest data of every symbol, ordered by symbol.
func (s *ServerV2) allLatestSorted() []dalcommon.OutgoingSubmissionData {
	result := s.collector.GetAllLatestData()
	sort.Slice(result, func(i, j int) bool { return result[i].Symbol < result[j].Symbol })
	return result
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Error().Err(err).Msg("failed to encode response")
	}
}
