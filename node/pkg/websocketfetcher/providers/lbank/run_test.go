package lbank

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nhooyr.io/websocket"
)

const (
	testTick = `{"tick":{"latest":0.6895,"vol":4013573.2},"type":"tick","pair":"dot_usdt","SERVER":"V2","TS":"2026-11-24T14:07:11.301"}`
	testPing = `{"action":"ping","ping":"1798086332465"}`
	// the other push type
	testDepth = `{"depth":{"asks":[["0.690","9810.9778"]],"bids":[["0.689","30391.9371"]]},"type":"depth","pair":"dot_usdt","SERVER":"V2","TS":"2026-11-24T14:07:10.695"}`
)

type fakeServer struct {
	url   string
	conns atomic.Int64
	pongs atomic.Int64
	// sent counts the repeated msg, over all connections
	sent atomic.Int64
}

// newFakeServer is an lbank stand-in: on each connection it pushes one tick
// and then msg every interval; an empty msg leaves the connection silent.
func newFakeServer(t *testing.T, msg string, interval time.Duration) *fakeServer {
	t.Helper()
	fs := &fakeServer{}
	var wg sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// before the hijack: server.Close waits for the handler only up to
		// there, so a later first Add would race wg.Wait
		wg.Add(1)
		defer wg.Done()
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		fs.conns.Add(1)

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		wg.Add(1)
		go func() {
			defer wg.Done()
			if conn.Write(ctx, websocket.MessageText, []byte(testTick)) != nil || msg == "" {
				return
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if conn.Write(ctx, websocket.MessageText, []byte(msg)) != nil {
						return
					}
					fs.sent.Add(1)
				}
			}
		}()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var pong Pong
			if json.Unmarshal(data, &pong) == nil && pong.Action == "pong" && pong.Pong == "1798086332465" {
				fs.pongs.Add(1)
			}
		}
	}))
	t.Cleanup(func() {
		server.Close()
		wg.Wait()
	})
	fs.url = "ws" + server.URL[len("http"):]
	return fs
}

// runFetcher runs a fetcher against fs until the test ends.
func runFetcher(t *testing.T, fs *fakeServer, readTimeout time.Duration) chan *common.FeedData {
	t.Helper()
	buffer := make(chan *common.FeedData, 1000)
	f, err := newFetcher(context.Background(),
		connParams{endpoint: fs.url, subscribeDelay: 10 * time.Millisecond, readTimeout: readTimeout},
		common.WithFeedMaps(common.FeedMaps{Separated: map[string][]int32{"DOT-USDT": {1}}}),
		common.WithFeedDataBuffer(buffer))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after context cancel")
		}
	})
	return buffer
}

func TestRun_SilentConnReconnects(t *testing.T) {
	fs := newFakeServer(t, "", 0)
	buffer := runFetcher(t, fs, 200*time.Millisecond)

	require.Eventually(t, func() bool { return fs.conns.Load() >= 3 && len(buffer) >= 3 },
		10*time.Second, 10*time.Millisecond, "silent conn did not reconnect")
}

// lbank pings are answered but are not data: they must not keep a connection
// without pushes open.
func TestRun_PingsDoNotKeepSilentConnOpen(t *testing.T) {
	const readTimeout = 500 * time.Millisecond
	fs := newFakeServer(t, testPing, readTimeout/10)
	runFetcher(t, fs, readTimeout)

	require.Eventually(t, func() bool { return fs.conns.Load() >= 3 },
		10*time.Second, 10*time.Millisecond, "pinged conn without data did not reconnect")
	assert.Positive(t, fs.pongs.Load(), "pings not answered")
}

// tick and depth pushes each count as activity on their own
func TestRun_DataKeepsConnOpen(t *testing.T) {
	for name, msg := range map[string]string{"tick": testTick, "depth": testDepth} {
		t.Run(name, func(t *testing.T) {
			const readTimeout = 500 * time.Millisecond
			const interval = 20 * time.Millisecond
			fs := newFakeServer(t, msg, interval)
			buffer := runFetcher(t, fs, readTimeout)

			// enough pushes to span several readTimeouts
			want := int64(4 * readTimeout / interval)
			require.Eventually(t, func() bool { return fs.sent.Load() >= want && len(buffer) > 0 },
				10*time.Second, 10*time.Millisecond, "data not pushed or delivered")
			assert.Equal(t, int64(1), fs.conns.Load(), "streaming conn reconnected")
		})
	}
}

func TestNew_ReadTimeout(t *testing.T) {
	fetcher, err := New(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ReadTimeout, fetcher.(*LbankFetcher).Ws.InactivityTimeout)
}
