package kraken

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
	f := &KrakenFetcher{}
	f.FeedMap = map[string][]int32{"BTC-USD": {1}}
	f.FeedDataBuffer = buf

	tests := []struct {
		name string
		raw  string
		want string // in the only log line; empty: nothing logged
		data int
	}{
		{"error", `{"error":"Currency pair not supported XBT/USD","method":"subscribe","success":false}`, `"error":"Currency pair not supported XBT/USD"`, 0},
		{"ack", `{"method":"subscribe","result":{"channel":"ticker","snapshot":true,"symbol":"BTC/USD"},"success":true}`, ``, 0},
		{"price", `{"channel":"ticker","type":"update","data":[{"symbol":"BTC/USD","last":1,"volume":10,"bid":1,"ask":2}]}`, ``, 1},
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
