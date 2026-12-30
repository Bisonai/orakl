package bybit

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
	f := &BybitFetcher{quotes: common.NewQuoteCache()}
	f.FeedMap = map[string][]int32{"BTCUSDT": {1}}
	f.FeedDataBuffer = buf

	tests := []struct {
		name string
		raw  string
		want string // in the only log line; empty: nothing logged
		data int
	}{
		{"error", `{"success":false,"ret_msg":"error:invalid op","conn_id":"a","op":"subscribe"}`, `"message":"error:invalid op"`, 0},
		{"ack", `{"success":true,"ret_msg":"subscribe","conn_id":"a","op":"subscribe"}`, ``, 0},
		{"pong", `{"success":true,"ret_msg":"pong","conn_id":"a","op":"ping"}`, ``, 0},
		{"price", `{"topic":"tickers.BTCUSDT","ts":1795417709000,"type":"snapshot","data":{"symbol":"BTCUSDT","lastPrice":"1","volume24h":"10"}}`, ``, 1},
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

func TestResponseToFeedData_MissingTimestamp(t *testing.T) {
	response := Response{}
	response.Data.Symbol = "BTCUSDT"
	_, err := ResponseToFeedData(response, map[string][]int32{"BTCUSDT": {1}})
	assert.Error(t, err)
}
