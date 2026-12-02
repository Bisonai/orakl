package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	dalcommon "bisonai.com/orakl/node/pkg/dal/common"
	"bisonai.com/orakl/node/pkg/dal/history"
	"bisonai.com/orakl/node/pkg/dal/hub"
	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"
)

// DAL API v2 (orakl#3075): /v2/symbols, /v2/latest-data-feeds, /v2/history,
// /v2/ws. Success bodies are {"data": ...}; errors are {"error": ErrorV2}.

// v2 error codes.
const (
	codeInvalidSymbol       = "invalid_symbol"
	codeInvalidParameter    = "invalid_parameter"
	codeUnauthorized        = "unauthorized"
	codeSymbolNotFound      = "symbol_not_found"
	codeNotFound            = "not_found"
	codeTooManyConnections  = "too_many_connections"
	codeKeyStoreUnavailable = "key_store_unavailable"
	codeHistoryDisabled     = "history_disabled"
	codeInternal            = "internal"
	codeInvalidRequest      = "invalid_request"
)

func isV2Path(path string) bool {
	return path == "/v2" || strings.HasPrefix(path, "/v2/")
}

// ErrorResponseV2 is the body of every non-2xx v2 response.
type ErrorResponseV2 struct {
	Error dalcommon.ErrorV2 `json:"error"`
}

// DataResponseV2 is the body of a successful v2 response.
type DataResponseV2 struct {
	Data any `json:"data"`
}

// LatestResponseV2 is the body of GET /v2/latest-data-feeds.
type LatestResponseV2 struct {
	Data    any      `json:"data"`
	Missing []string `json:"missing"`
}

// ColumnarV2 is the format=columnar body of GET /v2/latest-data-feeds.
type ColumnarV2 struct {
	Symbols        []string `json:"symbols"`
	Values         []string `json:"values"`
	AggregateTimes []string `json:"aggregateTimes"`
	Proofs         []string `json:"proofs"`
	FeedHashes     []string `json:"feedHashes"`
	Decimals       []int    `json:"decimals"`
}

// SeriesV2 is one symbol's history in GET /v2/history.
type SeriesV2 struct {
	Decimals int             `json:"decimals"`
	Points   []history.Point `json:"points"`
}

func writeErrorV2(w http.ResponseWriter, status int, code, message string, symbols []string) {
	writeJSON(w, status, ErrorResponseV2{Error: dalcommon.ErrorV2{Code: code, Message: message, Symbols: symbols}})
}

// writeErrorFor writes a v1 or v2 error body.
func writeErrorFor(w http.ResponseWriter, v2 bool, status int, code, message string) {
	if v2 {
		writeErrorV2(w, status, code, message, nil)
		return
	}
	writeError(w, status, message)
}

func (s *ServerV2) SymbolsHandlerV2(w http.ResponseWriter, r *http.Request) {
	result := s.hub.SymbolList()
	sort.Strings(result)
	writeJSON(w, http.StatusOK, DataResponseV2{Data: result})
}

// symbolsQueryV2 returns the symbols of the `symbols` query parameter, or nil
// (all) when it is absent. A present but empty or malformed list is an error.
func (s *ServerV2) symbolsQueryV2(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	q := r.URL.Query()
	if !q.Has("symbols") {
		return nil, true
	}
	symbols, err := s.parseSymbols(q.Get("symbols"))
	if err != nil {
		writeErrorV2(w, http.StatusBadRequest, codeInvalidSymbol, err.Error(), nil)
		return nil, false
	}
	return symbols, true
}

func (s *ServerV2) LatestFeedsHandlerV2(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	partial := false
	if raw := q.Get("partial"); raw != "" {
		var err error
		if partial, err = strconv.ParseBool(raw); err != nil {
			writeErrorV2(w, http.StatusBadRequest, codeInvalidParameter, fmt.Sprintf("invalid partial %q: use true or false", raw), nil)
			return
		}
	}
	format := q.Get("format")
	if format == "" {
		format = "rows"
	}
	if format != "rows" && format != "columnar" {
		writeErrorV2(w, http.StatusBadRequest, codeInvalidParameter, fmt.Sprintf("invalid format %q: use rows or columnar", format), nil)
		return
	}
	symbols, ok := s.symbolsQueryV2(w, r)
	if !ok {
		return
	}

	var feeds []dalcommon.FeedV2
	missing := []string{}
	if symbols == nil {
		for _, d := range s.allLatestSorted() {
			feeds = append(feeds, d.ToV2())
		}
	} else {
		for _, symbol := range symbols {
			data, err := s.collector.GetLatestData(symbol)
			if err != nil {
				missing = append(missing, symbol)
				continue
			}
			feeds = append(feeds, data.ToV2())
		}
		sort.Slice(feeds, func(i, j int) bool { return feeds[i].Symbol < feeds[j].Symbol })
		sort.Strings(missing)
		if len(missing) > 0 && !partial {
			writeErrorV2(w, http.StatusNotFound, codeSymbolNotFound, "symbol not found: "+strings.Join(missing, ","), missing)
			return
		}
	}
	if feeds == nil {
		feeds = []dalcommon.FeedV2{}
	}

	var data any = feeds
	if format == "columnar" {
		data = columnarV2(feeds)
	}
	writeJSON(w, http.StatusOK, LatestResponseV2{Data: data, Missing: missing})
}

func columnarV2(feeds []dalcommon.FeedV2) ColumnarV2 {
	c := ColumnarV2{
		Symbols:        make([]string, len(feeds)),
		Values:         make([]string, len(feeds)),
		AggregateTimes: make([]string, len(feeds)),
		Proofs:         make([]string, len(feeds)),
		FeedHashes:     make([]string, len(feeds)),
		Decimals:       make([]int, len(feeds)),
	}
	for i, f := range feeds {
		c.Symbols[i] = f.Symbol
		c.Values[i] = f.Value
		c.AggregateTimes[i] = f.AggregateTime
		c.Proofs[i] = f.Proof
		c.FeedHashes[i] = f.FeedHash
		c.Decimals[i] = f.Decimals
	}
	return c
}

func (s *ServerV2) HistoryHandlerV2(w http.ResponseWriter, r *http.Request) {
	symbols, ok := s.symbolsQueryV2(w, r)
	if !ok {
		return
	}
	if symbols == nil {
		s.serveHistory(w, r, s.collector.Symbols(), true, true)
		return
	}
	var unknown []string
	for _, symbol := range symbols {
		if _, ok := s.collector.Decimals(symbol); !ok {
			unknown = append(unknown, symbol)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		writeErrorV2(w, http.StatusNotFound, codeSymbolNotFound, "symbol not found: "+strings.Join(unknown, ","), unknown)
		return
	}
	s.serveHistory(w, r, symbols, false, true)
}

// buildHistoryV2 queries the store and encodes the /v2/history response.
func (s *ServerV2) buildHistoryV2(ctx context.Context, symbols []string, window, step time.Duration) ([]byte, error) {
	result, err := s.queryHistory(ctx, symbols, window, step)
	if err != nil {
		return nil, err
	}
	out := make(map[string]SeriesV2, len(result))
	for symbol, series := range result {
		decimals, _ := strconv.Atoi(series.Decimals)
		points := series.Points
		if points == nil {
			points = []history.Point{}
		}
		out[symbol] = SeriesV2{Decimals: decimals, Points: points}
	}
	return json.Marshal(DataResponseV2{Data: out})
}

// requestV2 is one /v2/ws client request.
type requestV2 struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params []string        `json:"params"`
}

// validID reports whether raw is an absent, null, number or string id.
func validID(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return true
	}
	switch t[0] {
	case '"':
		return true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	}
	return false
}

func (s *ServerV2) WSHandlerV2(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		log.Error().Err(err).Msg("failed to accept websocket connection")
		return
	}
	// closed by the hub on Unregister (or earlier, when it drops the client)

	label := keyLabelFrom(r.Context())

	s.hub.AddClientV2(c)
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
		s.handleRequestV2(c, label, data)
	}
}

// handleRequestV2 answers one /v2/ws message; a bad message gets an error
// reply and the connection stays open.
func (s *ServerV2) handleRequestV2(c *websocket.Conn, label string, data []byte) {
	var req requestV2
	if err := json.Unmarshal(data, &req); err != nil {
		wsRequestsTotal.WithLabelValues(label, methodLabelInvalid, resultError).Inc()
		s.hub.ReplyErrorV2(c, nil, codeInvalidRequest, "invalid JSON message")
		return
	}
	if !validID(req.ID) {
		wsRequestsTotal.WithLabelValues(label, methodLabelInvalid, resultError).Inc()
		s.hub.ReplyErrorV2(c, nil, codeInvalidRequest, "id must be a number or a string")
		return
	}

	switch req.Method {
	case hub.MethodSubscribe:
		added := s.hub.SubscribeV2(c, req.ID, req.Params)
		wsSubscriptionsTotal.WithLabelValues(label).Add(float64(added))
	case hub.MethodUnsubscribe:
		s.hub.UnsubscribeV2(c, req.ID, req.Params)
	case hub.MethodListSubscriptions:
		s.hub.ListSubscriptionsV2(c, req.ID)
	default:
		wsRequestsTotal.WithLabelValues(label, methodLabelInvalid, resultError).Inc()
		msg := "missing method"
		if req.Method != "" {
			msg = "unknown method: " + req.Method
		}
		s.hub.ReplyErrorV2(c, req.ID, codeInvalidRequest, msg)
		return
	}
	wsRequestsTotal.WithLabelValues(label, req.Method, resultOK).Inc()
}
