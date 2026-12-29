package gateio

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/wss"
	"bisonai.com/orakl/node/pkg/wss/wsstest"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

func handleRaw(t *testing.T, f *GateioFetcher, raw string) {
	t.Helper()
	var msg map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &msg))
	require.NoError(t, f.handleMessage(context.Background(), msg))
}

func TestHandleMessage_MergesTickerAndBook(t *testing.T) {
	buf := make(chan *common.FeedData, 10)
	f := &GateioFetcher{quotes: common.NewQuoteCache()}
	f.FeedMap = map[string][]int32{"KAIA-USDT": {1}}
	f.FeedDataBuffer = buf

	handleRaw(t, f, `{"time":1795417681,"time_ms":1795417681082,"channel":"spot.book_ticker","event":"update","result":{"t":1795417681077,"u":1,"s":"KAIA_USDT","b":"0.0285","B":"1","a":"0.0287","A":"1"}}`)
	assert.Len(t, buf, 0, "book before ticker: no 24h volume yet")

	handleRaw(t, f, `{"time":1795417681,"time_ms":1795417681068,"channel":"spot.tickers","event":"update","result":{"currency_pair":"KAIA_USDT","last":"0.0286","base_volume":"1000"}}`)
	require.Len(t, buf, 1)
	fd := <-buf
	assert.Equal(t, int32(1), fd.FeedID)
	assert.Equal(t, 0.0286, fd.Value, "last trade")
	assert.Equal(t, 1000.0, fd.Volume)
	assert.Equal(t, 0.0285, fd.Bid)
	assert.Equal(t, 0.0287, fd.Ask)
	require.NotNil(t, fd.BookTimestamp)
	assert.Equal(t, int64(1795417681077), fd.BookTimestamp.UnixMilli())
}

func rejection(channel, message string, payload []string) map[string]any {
	return map[string]any{
		"time":    1795417681,
		"channel": channel,
		"event":   "subscribe",
		"payload": payload,
		"error":   map[string]any{"code": 2, "message": message},
		"result":  nil,
	}
}

// reject passes a rejected subscribe to the fetcher and returns what it sent.
func reject(t *testing.T, channel, message string, payload []string) []Subscription {
	t.Helper()
	w := &wsstest.Writer{}
	f := &GateioFetcher{quotes: common.NewQuoteCache()}
	require.NoError(t, f.handleMessage(wss.ContextWithWriter(context.Background(), w), rejection(channel, message, payload)))

	sent := []Subscription{}
	for _, frame := range w.Frames() {
		var sub Subscription
		require.NoError(t, json.Unmarshal([]byte(frame), &sub))
		sent = append(sent, sub)
	}
	return sent
}

func TestSubscribeRejection_ResendsWithoutUnknownPair(t *testing.T) {
	for _, channel := range []string{"spot.tickers", BookTickerChannel} {
		sent := reject(t, channel, "unknown currency pair: BAD_USDT", []string{"BTC_USDT", "BAD_USDT", "ETH_USDT"})
		require.Len(t, sent, 1, channel)
		assert.Equal(t, channel, sent[0].Channel)
		assert.Equal(t, "subscribe", sent[0].Event)
		assert.Equal(t, []string{"BTC_USDT", "ETH_USDT"}, sent[0].Payload)
		assert.Positive(t, sent[0].Time)
	}
}

func TestSubscribeRejection_LogsWithoutResend(t *testing.T) {
	tests := map[string]struct {
		message string
		payload []string
	}{
		"unknown pair not in payload": {"unknown currency pair: BAD_USDT", []string{"BTC_USDT", "ETH_USDT"}},
		"no pair left":                {"unknown currency pair: BAD_USDT", []string{"BAD_USDT"}},
		"empty payload":               {"unknown currency pair: BAD_USDT", []string{}},
		"missing payload":             {"unknown currency pair: BAD_USDT", nil},
		"other error":                 {"invalid argument", []string{"BTC_USDT", "ETH_USDT"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			prevLogger := log.Logger
			log.Logger = zerolog.New(&buf)
			defer func() { log.Logger = prevLogger }()

			assert.Empty(t, reject(t, "spot.tickers", tt.message, tt.payload))

			var entry struct {
				Level   string   `json:"level"`
				Player  string   `json:"Player"`
				Channel string   `json:"channel"`
				Error   string   `json:"error"`
				Pairs   []string `json:"pairs"`
			}
			require.NoError(t, json.Unmarshal(buf.Bytes(), &entry), "expected one log line")
			assert.Equal(t, "warn", entry.Level)
			assert.Equal(t, "Gateio", entry.Player)
			assert.Equal(t, "spot.tickers", entry.Channel)
			assert.Equal(t, tt.message, entry.Error)
			assert.ElementsMatch(t, tt.payload, entry.Pairs)
		})
	}
}

func TestSubscribeRejection_RepeatedRejectionsEnd(t *testing.T) {
	// the same error again: the pair is already gone
	sent := reject(t, "spot.tickers", "unknown currency pair: BAD_USDT", []string{"BTC_USDT", "BAD_USDT"})
	require.Len(t, sent, 1)
	assert.Empty(t, reject(t, "spot.tickers", "unknown currency pair: BAD_USDT", sent[0].Payload))

	// another pair rejected each time: one pair less per resend
	payload := []string{"A_USDT", "B_USDT", "C_USDT"}
	for _, want := range [][]string{{"B_USDT", "C_USDT"}, {"C_USDT"}} {
		sent := reject(t, "spot.tickers", "unknown currency pair: "+payload[0], payload)
		require.Len(t, sent, 1)
		require.Equal(t, want, sent[0].Payload)
		payload = sent[0].Payload
	}
	assert.Empty(t, reject(t, "spot.tickers", "unknown currency pair: "+payload[0], payload))
}

func TestSubscribeRejection_HandledAfterReconnect(t *testing.T) {
	// the server rejects a subscribe with BAD_USDT and closes the connection
	// after one without it
	accepted := make(chan []string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		for {
			var sub Subscription
			if wsjson.Read(r.Context(), conn, &sub) != nil {
				return
			}
			if !slices.Contains(sub.Payload, "BAD_USDT") {
				select {
				case accepted <- sub.Payload:
				default:
				}
				_ = conn.Close(websocket.StatusNormalClosure, "")
				return
			}
			if wsjson.Write(r.Context(), conn, rejection(sub.Channel, "unknown currency pair: BAD_USDT", sub.Payload)) != nil {
				return
			}
		}
	}))
	defer server.Close()

	ws, err := wss.NewWebsocketHelper(context.Background(),
		wss.WithEndpoint("ws"+server.URL[len("http"):]),
		wss.WithSubscriptions([]any{Subscription{
			Time:    1795417681,
			Channel: "spot.tickers",
			Event:   "subscribe",
			Payload: []string{"BTC_USDT", "BAD_USDT", "ETH_USDT"},
		}}),
		wss.WithSubscribeDelay(10*time.Millisecond))
	require.NoError(t, err)
	f := &GateioFetcher{quotes: common.NewQuoteCache()}
	f.Ws = ws

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// one resend per connection
	for i := 0; i < 2; i++ {
		select {
		case payload := <-accepted:
			assert.Equal(t, []string{"BTC_USDT", "ETH_USDT"}, payload)
		case <-time.After(10 * time.Second):
			t.Fatalf("no resend on connection %d", i+1)
		}
	}
}
