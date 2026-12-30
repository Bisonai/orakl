package hub

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"sort"
	"strings"

	dalcommon "bisonai.com/orakl/node/pkg/dal/common"
	"nhooyr.io/websocket"
)

// v2 WebSocket protocol (/v2/ws, orakl#3075): every request gets one ReplyV2;
// data messages are EventV2. Replies and data share the client's send queue,
// so a SUBSCRIBE reply always precedes the snapshots it triggers.

// WS v2 methods.
const (
	MethodSubscribe         = "SUBSCRIBE"
	MethodUnsubscribe       = "UNSUBSCRIBE"
	MethodListSubscriptions = "LIST_SUBSCRIPTIONS"
)

// SubscribeResultV2 is the result of a v2 SUBSCRIBE.
type SubscribeResultV2 struct {
	Subscribed []string `json:"subscribed"`
	Invalid    []string `json:"invalid"`
}

// UnsubscribeResultV2 is the result of a v2 UNSUBSCRIBE.
type UnsubscribeResultV2 struct {
	Unsubscribed []string `json:"unsubscribed"`
}

// ListResultV2 is the result of a v2 LIST_SUBSCRIPTIONS.
type ListResultV2 struct {
	Subscriptions []string `json:"subscriptions"`
}

// hijackRecorder keeps the connection websocket.Accept takes over.
type hijackRecorder struct {
	http.ResponseWriter
	conn net.Conn
}

func (r *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(r.ResponseWriter).Hijack()
	r.conn = conn
	return conn, rw, err
}

// AcceptV2 upgrades a /v2/ws request and registers the client.
func (h *Hub) AcceptV2(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	rec := &hijackRecorder{ResponseWriter: w}
	client, err := websocket.Accept(rec, r, nil)
	if err != nil {
		return nil, err
	}
	h.addClientV2(client, rec.conn)
	return client, nil
}

func (h *Hub) addClientV2(client *websocket.Conn, conn net.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.Clients[client]; !ok {
		h.Clients[client] = make(map[string]struct{})
	}
	h.conns[client] = conn
	h.senderLocked(client)
}

// resolveLocked maps a requested symbol to a served one: exact match first,
// else upper-cased (as the REST API). h.mu must be held.
func (h *Hub) resolveLocked(symbol string) (string, bool) {
	if _, ok := h.Symbols[symbol]; ok {
		return symbol, true
	}
	upper := strings.ToUpper(symbol)
	_, ok := h.Symbols[upper]
	return upper, ok
}

// SubscribeV2 subscribes client to params, replies, then queues one snapshot
// per newly subscribed symbol that has data. It returns the number of new
// subscriptions.
func (h *Hub) SubscribeV2(client *websocket.Conn, id json.RawMessage, params []string) int {
	// Snapshot data is read before taking h.mu for writing (collector locks are
	// never taken under it). The reply and snapshots are then queued in the same
	// h.mu hold as the subscription, so no broadcast for these symbols can be
	// queued before them.
	h.mu.RLock()
	col := h.collector
	candidates := make([]string, 0, len(params))
	for _, param := range params {
		if symbol, known := h.resolveLocked(strings.TrimSpace(param)); known {
			candidates = append(candidates, symbol)
		}
	}
	h.mu.RUnlock()
	latest := map[string]*dalcommon.OutgoingSubmissionData{}
	if col != nil {
		for _, symbol := range candidates {
			if data, err := col.GetLatestData(symbol); err == nil {
				latest[symbol] = data
			}
		}
	}

	h.mu.Lock()
	subscriptions, ok := h.Clients[client]
	if !ok {
		// dropped and being closed: clients are registered before their first read
		h.mu.Unlock()
		return 0
	}
	result := SubscribeResultV2{Subscribed: []string{}, Invalid: []string{}}
	var added []string
	seen := map[string]bool{}
	for _, param := range params {
		symbol, known := h.resolveLocked(strings.TrimSpace(param))
		if seen[symbol] {
			continue
		}
		seen[symbol] = true
		if !known {
			result.Invalid = append(result.Invalid, param)
			continue
		}
		result.Subscribed = append(result.Subscribed, symbol)
		if _, dup := subscriptions[symbol]; !dup {
			subscriptions[symbol] = struct{}{}
			added = append(added, symbol)
		}
	}
	sort.Strings(result.Subscribed)
	sort.Strings(result.Invalid)
	sort.Strings(added)

	msgs := []any{dalcommon.ReplyV2{ID: id, Result: result}}
	for _, symbol := range added {
		if data, ok := latest[symbol]; ok {
			msgs = append(msgs, dalcommon.EventV2{Event: dalcommon.EventSnapshot, Data: data.ToV2()})
		}
	}
	full := h.enqueueLocked(client, msgs...)
	h.mu.Unlock()

	if full {
		h.dropClient(client, websocket.StatusPolicyViolation, "send queue full")
	}
	return len(added)
}

// UnsubscribeV2 removes params from client's subscriptions and replies with
// the ones that were subscribed.
func (h *Hub) UnsubscribeV2(client *websocket.Conn, id json.RawMessage, params []string) {
	h.mu.Lock()
	result := UnsubscribeResultV2{Unsubscribed: []string{}}
	if subscriptions, ok := h.Clients[client]; ok {
		for _, param := range params {
			symbol, _ := h.resolveLocked(strings.TrimSpace(param))
			if _, subscribed := subscriptions[symbol]; subscribed {
				delete(subscriptions, symbol)
				result.Unsubscribed = append(result.Unsubscribed, symbol)
			}
		}
	}
	sort.Strings(result.Unsubscribed)
	h.mu.Unlock()
	h.enqueue(client, dalcommon.ReplyV2{ID: id, Result: result})
}

// ListSubscriptionsV2 replies with client's subscriptions.
func (h *Hub) ListSubscriptionsV2(client *websocket.Conn, id json.RawMessage) {
	h.mu.RLock()
	result := ListResultV2{Subscriptions: make([]string, 0, len(h.Clients[client]))}
	for symbol := range h.Clients[client] {
		result.Subscriptions = append(result.Subscriptions, symbol)
	}
	h.mu.RUnlock()
	sort.Strings(result.Subscriptions)
	h.enqueue(client, dalcommon.ReplyV2{ID: id, Result: result})
}

// ReplyErrorV2 replies to a request that failed (invalid JSON, unknown method).
func (h *Hub) ReplyErrorV2(client *websocket.Conn, id json.RawMessage, code, message string) {
	h.enqueue(client, dalcommon.ReplyV2{ID: id, Error: &dalcommon.ErrorV2{Code: code, Message: message}})
}

// enqueue queues msgs for client in order. A full queue drops the client, as
// a broadcast does.
func (h *Hub) enqueue(client *websocket.Conn, msgs ...any) {
	h.mu.Lock()
	full := h.enqueueLocked(client, msgs...)
	h.mu.Unlock()
	if full {
		h.dropClient(client, websocket.StatusPolicyViolation, "send queue full")
	}
}

// enqueueLocked queues msgs for client in order and reports whether its queue
// was full (the rest are not queued). Nothing is queued for a client the hub
// dropped. h.mu must be held for writing.
func (h *Hub) enqueueLocked(client *websocket.Conn, msgs ...any) bool {
	send, ok := h.senders[client]
	if !ok {
		return false
	}
	for _, msg := range msgs {
		select {
		case send <- msg:
		default:
			return true
		}
	}
	return false
}
