package dalstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	dalcommon "bisonai.com/orakl/node/pkg/dal/common"
	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"
)

const (
	upstreamRequestTimeout = 10 * time.Second
	// subscribeChunk bounds a SUBSCRIBE message well below DAL's read limit.
	subscribeChunk = 100
	// readLimit for one DAL message (a single submission is ~0.5 KB).
	readLimit = 1 << 20
)

// Upstream keeps one WebSocket to DAL subscribed to every symbol and feeds
// its messages into the hub.
type Upstream struct {
	cfg  Config
	hub  *Hub
	http *http.Client
	// nextID numbers /v2/ws requests
	nextID atomic.Int64
}

func NewUpstream(cfg Config, hub *Hub) *Upstream {
	return &Upstream{cfg: cfg, hub: hub, http: &http.Client{Timeout: upstreamRequestTimeout}}
}

// Run connects and reconnects with backoff and jitter until ctx is done.
func (u *Upstream) Run(ctx context.Context) {
	backoff := u.cfg.MinBackoff
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			upstreamReconnects.Inc()
		}
		received, err := u.runOnce(ctx)
		u.hub.SetConnected(false)
		if ctx.Err() != nil {
			return
		}
		if received {
			backoff = u.cfg.MinBackoff
		}
		// full jitter in [backoff/2, backoff)
		wait := backoff/2 + time.Duration(rand.Int64N(int64(backoff/2)+1))
		log.Warn().Err(err).Dur("retryIn", wait).Msg("DAL upstream disconnected")
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, u.cfg.MaxBackoff)
	}
}

// runOnce runs one connection; received reports whether any data arrived.
func (u *Upstream) runOnce(ctx context.Context) (received bool, err error) {
	symbols, err := u.fetchSymbols(ctx)
	if err != nil {
		return false, err
	}
	if len(symbols) == 0 {
		return false, errors.New("DAL returned no symbols")
	}
	u.hub.SetSymbols(symbols)

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	dialCtx, dialCancel := context.WithTimeout(connCtx, upstreamRequestTimeout)
	conn, _, err := websocket.Dial(dialCtx, wsURL(u.cfg.DALURL), &websocket.DialOptions{
		HTTPHeader: http.Header{"X-API-Key": []string{u.cfg.APIKey}},
	})
	dialCancel()
	if err != nil {
		return false, fmt.Errorf("dial: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(readLimit)

	if err := u.subscribe(connCtx, conn, symbols); err != nil {
		return false, err
	}
	u.hub.SetConnected(true)
	log.Info().Int("symbols", len(symbols)).Msg("DAL upstream connected")

	// waited for, so a stale refresh cannot overwrite the next connection's symbols
	var refresh sync.WaitGroup
	refresh.Add(1)
	go func() { defer refresh.Done(); u.refreshSymbols(connCtx, cancel, conn) }()
	defer func() { cancel(); refresh.Wait() }()

	for {
		readCtx, readCancel := context.WithTimeout(connCtx, u.cfg.StaleAfter)
		_, data, err := conn.Read(readCtx)
		readCancel()
		if err != nil {
			if connCtx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				err = fmt.Errorf("no DAL message for %s", u.cfg.StaleAfter)
			}
			return received, err
		}
		received = true
		u.handleMessage(data)
	}
}

// messageV2 is any /v2/ws message: a data event (Event set) or a reply to a
// request (ID echoed, Result or Error set).
type messageV2 struct {
	Event  string             `json:"event"`
	Data   dalcommon.FeedV2   `json:"data"`
	Result *subscribeResult   `json:"result"`
	Error  *dalcommon.ErrorV2 `json:"error"`
}

type subscribeResult struct {
	Invalid []string `json:"invalid"`
}

// handleMessage applies snapshot and update events (Apply keeps the newest
// per symbol) and logs subscribe replies that name unknown symbols or errors.
func (u *Upstream) handleMessage(data []byte) {
	var msg messageV2
	if err := json.Unmarshal(data, &msg); err != nil {
		log.Warn().Err(err).Msg("invalid DAL message")
		return
	}
	switch {
	case msg.Event == dalcommon.EventSnapshot || msg.Event == dalcommon.EventUpdate:
		d := msg.Data
		if err := u.hub.Apply(dalcommon.OutgoingSubmissionData{
			Symbol:        d.Symbol,
			Value:         d.Value,
			AggregateTime: d.AggregateTime,
			Proof:         d.Proof,
			FeedHash:      d.FeedHash,
			Decimals:      strconv.Itoa(d.Decimals),
		}); err != nil {
			log.Warn().Err(err).Msg("invalid DAL message")
		}
	case msg.Error != nil:
		log.Warn().Str("code", msg.Error.Code).Str("message", msg.Error.Message).Msg("DAL error reply")
	case msg.Result != nil && len(msg.Result.Invalid) > 0:
		log.Warn().Strs("invalid", msg.Result.Invalid).Msg("DAL does not serve subscribed symbols")
	}
}

// refreshSymbols re-fetches /v2/symbols and subscribes to all of them. Only
// symbols DAL did not serve at connect time need it (DAL keeps subscriptions
// of removed symbols and ignores duplicates); re-sending all is cheap and does
// not depend on that. A failed subscribe closes the connection, so it is
// rebuilt.
func (u *Upstream) refreshSymbols(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn) {
	t := time.NewTicker(u.cfg.SymbolsRefresh)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		symbols, err := u.fetchSymbols(ctx)
		if err != nil {
			log.Warn().Err(err).Msg("failed to refresh DAL symbols")
			continue
		}
		if len(symbols) == 0 {
			continue
		}
		if added := u.hub.SetSymbols(symbols); len(added) > 0 {
			log.Info().Strs("added", added).Msg("new DAL symbols")
		}
		if err := u.subscribe(ctx, conn, symbols); err != nil {
			log.Warn().Err(err).Msg("failed to subscribe to DAL symbols")
			cancel()
			return
		}
	}
}

func (u *Upstream) subscribe(ctx context.Context, conn *websocket.Conn, symbols []string) error {
	for i := 0; i < len(symbols); i += subscribeChunk {
		chunk := symbols[i:min(i+subscribeChunk, len(symbols))]
		b, err := json.Marshal(map[string]any{"id": u.nextID.Add(1), "method": "SUBSCRIBE", "params": chunk})
		if err != nil {
			return err
		}
		wctx, wcancel := context.WithTimeout(ctx, upstreamRequestTimeout)
		err = conn.Write(wctx, websocket.MessageText, b)
		wcancel()
		if err != nil {
			return fmt.Errorf("subscribe: %w", err)
		}
	}
	return nil
}

func (u *Upstream) fetchSymbols(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.cfg.DALURL+"/v2/symbols", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", u.cfg.APIKey)
	resp, err := u.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET /v2/symbols: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return nil, fmt.Errorf("GET /v2/symbols: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var body struct {
		Data []string `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, readLimit)).Decode(&body); err != nil {
		return nil, fmt.Errorf("GET /v2/symbols: %w", err)
	}
	return body.Data, nil
}
