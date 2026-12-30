package bitstamp

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleMessage_ErrorResponse(t *testing.T) {
	var logs bytes.Buffer
	prevLogger := log.Logger
	log.Logger = zerolog.New(&logs)
	defer func() { log.Logger = prevLogger }()

	buf := make(chan *common.FeedData, 10)
	f := &BitstampFetcher{quotes: common.NewQuoteCache()}
	f.FeedMap = map[string][]int32{"BTCUSD": {1}}
	f.FeedDataBuffer = buf

	tests := []struct {
		name string
		raw  string
		want string // in the only log line; empty: nothing logged
		data int
	}{
		{"error", `{"event":"bts:error","channel":"","data":{"code":4009,"message":"Connection is unauthorized."}}`, `"code":4009`, 0},
		{"error for the book channel", `{"event":"bts:error","channel":"order_book_badusd","data":{"code":null,"message":"Bad subscription string."}}`, `Bad subscription string.`, 0},
		{"ack", `{"event":"bts:subscription_succeeded","channel":"live_trades_btcusd","data":{}}`, ``, 0},
		{"price", `{"event":"trade","channel":"live_trades_btcusd","data":{"price":1,"microtimestamp":"1795417709000000"}}`, ``, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs.Reset()
			var msg map[string]any
			require.NoError(t, json.Unmarshal([]byte(tt.raw), &msg))
			require.NoError(t, f.handleMessage(context.Background(), msg))
			require.Len(t, buf, tt.data)
			for len(buf) > 0 {
				<-buf
			}
			if tt.want == "" {
				assert.Empty(t, logs.String())
				return
			}
			assert.Equal(t, 1, bytes.Count(logs.Bytes(), []byte("\n")), logs.String())
			assert.Contains(t, logs.String(), "returned an error response")
			assert.Contains(t, logs.String(), tt.want)
		})
	}
}
