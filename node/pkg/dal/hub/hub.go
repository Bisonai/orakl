package hub

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/dal/collector"
	dalcommon "bisonai.com/orakl/node/pkg/dal/common"
	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

type Subscription struct {
	Method string   `json:"method"`
	Params []string `json:"params"`
}

type Hub struct {
	Symbols map[string]struct{}
	// streams is the stream currently broadcast for each served symbol. Data
	// from any other stream (removed symbol, or a re-added symbol's old stream
	// still draining) is not delivered.
	streams    map[string]chan *dalcommon.OutgoingSubmissionData
	Clients    map[*websocket.Conn]map[string]struct{}
	Register   chan *websocket.Conn
	Unregister chan *websocket.Conn
	// senders queues each client's messages for its writer goroutine, so a
	// slow client never delays a broadcast to the others.
	senders map[*websocket.Conn]chan any
	// v2 marks clients of /v2/ws: they get EventV2 messages and replies.
	v2 map[*websocket.Conn]struct{}
	// collector serves the snapshot sent on subscribe; set by Start.
	collector *collector.Collector
	// ctx is set by Start; symbols added after it get their broadcaster at once.
	ctx context.Context
	mu  sync.RWMutex
}

const (
	CleanupInterval = time.Hour
	WriteTimeout    = 10 * time.Second
)

// sendQueueSize bounds a client's unsent messages, ~7 s of every symbol
// (~550 msg/s); a client that falls further behind is disconnected. A var so
// tests can lower it.
var sendQueueSize = 4096

func HubSetup(ctx context.Context, configs []types.Config) *Hub {
	symbolsMap := make(map[string]struct{})
	for _, config := range configs {
		symbolsMap[config.Name] = struct{}{}
	}

	hub := NewHub(symbolsMap)
	return hub
}

func NewHub(symbols map[string]struct{}) *Hub {
	return &Hub{
		Symbols:    symbols,
		streams:    make(map[string]chan *dalcommon.OutgoingSubmissionData),
		Clients:    make(map[*websocket.Conn]map[string]struct{}),
		senders:    make(map[*websocket.Conn]chan any),
		v2:         make(map[*websocket.Conn]struct{}),
		Register:   make(chan *websocket.Conn),
		Unregister: make(chan *websocket.Conn),
	}
}

// Start starts the hub's goroutines and returns.
func (h *Hub) Start(ctx context.Context, collector *collector.Collector) {
	go h.handleClientRegistration(ctx)

	h.mu.Lock()
	h.ctx = ctx
	h.collector = collector
	streams := collector.Streams()
	for symbol := range h.Symbols {
		if stream, ok := streams[symbol]; ok {
			h.streams[symbol] = stream
			go h.broadcastDataForSymbol(ctx, symbol, stream)
		}
	}
	h.mu.Unlock()

	go h.cleanupJob(ctx)
}

// SymbolList returns the subscribable symbols.
func (h *Hub) SymbolList() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]string, 0, len(h.Symbols))
	for symbol := range h.Symbols {
		out = append(out, symbol)
	}
	return out
}

// AddSymbols makes symbols subscribable and broadcasts their streams (a
// config reload added them).
func (h *Hub) AddSymbols(streams map[string]chan *dalcommon.OutgoingSubmissionData) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for symbol, stream := range streams {
		if _, ok := h.Symbols[symbol]; ok {
			continue
		}
		h.Symbols[symbol] = struct{}{}
		h.streams[symbol] = stream
		if h.ctx != nil {
			go h.broadcastDataForSymbol(h.ctx, symbol, stream)
		}
	}
}

// RemoveSymbols stops serving symbols (a config reload removed them): they are
// no longer subscribable or delivered. Client subscriptions are kept, so a
// client subscribed to a symbol receives it again once a later reload re-adds
// it, without resubscribing. The broadcaster ends when the collector closes
// the stream.
func (h *Hub) RemoveSymbols(symbols []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, symbol := range symbols {
		delete(h.Symbols, symbol)
		delete(h.streams, symbol)
	}
}

// HandleSubscription subscribes client to the known symbols in msg, queues
// each new subscription's latest value (if any) as a snapshot, and returns the
// number of new subscriptions (known symbols not already subscribed).
func (h *Hub) HandleSubscription(client *websocket.Conn, msg Subscription) int {
	// read the snapshot before taking h.mu: collector locks are never taken under it
	h.mu.RLock()
	col := h.collector
	h.mu.RUnlock()
	snapshot := map[string]*dalcommon.OutgoingSubmissionData{}
	if col != nil {
		for _, param := range msg.Params {
			symbol := strings.TrimPrefix(param, "submission@")
			if data, err := col.GetLatestData(symbol); err == nil {
				snapshot[symbol] = data
			}
		}
	}

	h.mu.Lock()
	subscriptions, ok := h.Clients[client]
	if !ok {
		subscriptions = map[string]struct{}{}
	}
	send := h.senderLocked(client)

	valid := 0
	full := false
	for _, param := range msg.Params {
		symbol := strings.TrimPrefix(param, "submission@")
		if _, ok := h.Symbols[symbol]; !ok {
			continue
		}
		if _, dup := subscriptions[symbol]; dup {
			continue
		}
		subscriptions[symbol] = struct{}{}
		valid++
		// queued under h.mu, so it precedes any broadcast for symbol
		if data, ok := snapshot[symbol]; ok && !full {
			select {
			case send <- data:
			default:
				full = true
			}
		}
	}
	h.Clients[client] = subscriptions
	h.mu.Unlock()

	if full {
		h.dropClient(client, websocket.StatusPolicyViolation, "send queue full")
	}
	return valid
}

// senderLocked returns client's send queue, starting its writer if needed.
// h.mu must be held for writing.
func (h *Hub) senderLocked(client *websocket.Conn) chan any {
	if send, ok := h.senders[client]; ok {
		return send
	}
	ctx := h.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	send := make(chan any, sendQueueSize)
	h.senders[client] = send
	go h.writeLoop(ctx, client, send)
	return send
}

// writeLoop writes client's queued messages until the queue is closed (client
// removed) or a write fails (client dropped).
func (h *Hub) writeLoop(ctx context.Context, client *websocket.Conn, send chan any) {
	for data := range send {
		writeCtx, cancel := context.WithTimeout(ctx, WriteTimeout)
		err := wsjson.Write(writeCtx, client, data)
		cancel()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Warn().Err(err).Msg("failed to write message to client")
			}
			h.dropClient(client, websocket.StatusGoingAway, "write failed")
			return
		}
	}
}

// dropClient removes client, stops its writer and closes it in the background.
func (h *Hub) dropClient(client *websocket.Conn, code websocket.StatusCode, reason string) {
	h.mu.Lock()
	if !h.deleteClientLocked(client) {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	closeAsync([]*websocket.Conn{client}, code, reason)
}

// deleteClientLocked forgets client and closes its send queue; it reports
// whether client was known. h.mu must be held for writing.
func (h *Hub) deleteClientLocked(client *websocket.Conn) bool {
	_, known := h.Clients[client]
	send, hasSender := h.senders[client]
	if hasSender {
		close(send)
		delete(h.senders, client)
	}
	delete(h.Clients, client)
	delete(h.v2, client)
	return known || hasSender
}

func (h *Hub) handleClientRegistration(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case client := <-h.Register:
			h.addClient(client)
		case client := <-h.Unregister:
			h.removeClient(client)
		}
	}
}

func (h *Hub) addClient(client *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.Clients[client]; !ok {
		h.Clients[client] = make(map[string]struct{})
	}
	h.senderLocked(client)
}

func (h *Hub) removeClient(client *websocket.Conn) {
	// Closed after unlock: the close handshake can block for seconds.
	h.dropClient(client, websocket.StatusNormalClosure, "")
}

// closeAsync closes clients in the background, outside h.mu: Close waits up to
// ~5 s each way for the peer's close frame, which must not stall the hub.
// Closing an already closed conn is a no-op in nhooyr websocket, and Close is
// safe to call concurrently with an in-flight Write.
func closeAsync(clients []*websocket.Conn, code websocket.StatusCode, reason string) {
	for _, client := range clients {
		go func(c *websocket.Conn) {
			if err := c.Close(code, reason); err != nil && !errors.Is(err, net.ErrClosed) {
				log.Warn().Err(err).Msg("failed to write close message")
			}
		}(client)
	}
}

func (h *Hub) broadcastDataForSymbol(ctx context.Context, symbol string, stream chan *dalcommon.OutgoingSubmissionData) {
	for data := range stream {
		h.castSubmissionData(ctx, data, symbol, stream)
	}
}

// castSubmissionData queues data for the clients subscribed to symbol, if
// stream is the symbol's current stream. It never waits on a client: one whose
// queue is full is disconnected.
func (h *Hub) castSubmissionData(_ context.Context, data *dalcommon.OutgoingSubmissionData, symbol string, stream chan *dalcommon.OutgoingSubmissionData) {
	var full []*websocket.Conn
	var v2msg any // built once, on the first v2 subscriber

	h.mu.RLock()
	if current, ok := h.streams[symbol]; !ok || current != stream {
		h.mu.RUnlock()
		return
	}
	for client, subscriptions := range h.Clients {
		if _, ok := subscriptions[symbol]; !ok {
			continue
		}
		send, ok := h.senders[client]
		if !ok {
			continue
		}
		var msg any = data
		if _, isV2 := h.v2[client]; isV2 {
			if v2msg == nil {
				v2msg = dalcommon.EventV2{Event: dalcommon.EventUpdate, Data: data.ToV2()}
			}
			msg = v2msg
		}
		select {
		case send <- msg:
		default:
			full = append(full, client)
		}
	}
	h.mu.RUnlock()

	for _, client := range full {
		log.Warn().Str("symbol", symbol).Msg("client send queue full, disconnecting")
		h.dropClient(client, websocket.StatusPolicyViolation, "send queue full")
	}
}

func (h *Hub) cleanupJob(ctx context.Context) {
	ticker := time.NewTicker(CleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.cleanup()
		}
	}
}

func (h *Hub) cleanup() {
	var idle []*websocket.Conn
	h.mu.Lock()
	for client, subscriptions := range h.Clients {
		if len(subscriptions) == 0 {
			h.deleteClientLocked(client)
			idle = append(idle, client)
		}
	}
	h.mu.Unlock()

	closeAsync(idle, websocket.StatusNormalClosure, "")
}
