//nolint:all
package test

import (
	"context"
	"sync"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/dal/apiv2"
	"bisonai.com/orakl/node/pkg/dal/common"
	"bisonai.com/orakl/node/pkg/dal/history"
	"bisonai.com/orakl/node/pkg/utils/request"
	wsfcommon "bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/wss"
	"github.com/stretchr/testify/assert"
)

func TestApiControllerRun(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	time.Sleep(10 * time.Millisecond)
	assert.True(t, testItems.Collector.IsRunning)
}

func TestApiGetHealthCheck(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	result, err := request.RequestRaw(request.WithEndpoint(testItems.MockDal.URL))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}

	assert.Equal(t, 200, result.StatusCode)
}

func TestApiGetSymbols(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	result, err := request.Request[symbolsResponse](request.WithEndpoint(testItems.MockDal.URL+"/v2/symbols"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}

	assert.Greater(t, len(result.Data), 0)
	assert.NotEmpty(t, result.Data)
}

func TestApiGetLatestAll(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	sampleSubmissionData, err := generateSampleSubmissionData(
		testItems.TmpConfig.ID,
		int64(15),
		time.Now(),
		1,
		"test-aggregate",
	)
	if err != nil {
		t.Fatalf("error generating sample submission data: %v", err)
	}

	publishAndAwait(ctx, t, testItems, "test-aggregate", *sampleSubmissionData)

	result, err := request.Request[latestResponse](request.WithEndpoint(testItems.MockDal.URL+"/v2/feeds"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}
	expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, sampleSubmissionData)
	if err != nil {
		t.Fatalf("error converting sample submission data to outgoing data: %v", err)
	}

	assert.Greater(t, len(result.Data), 0)
	if len(result.Data) > 0 {
		assert.Equal(t, expected.ToV2(), result.Data[0])
	}
	assert.Empty(t, result.Missing)
}

func TestShouldFailWithoutApiKey(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	resp, err := request.RequestRaw(request.WithEndpoint(testItems.MockDal.URL))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}

	assert.Equal(t, 200, resp.StatusCode)

	result, err := request.RequestRaw(request.WithEndpoint(testItems.MockDal.URL + "/v2/feeds?symbols=test-aggregate"))

	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}

	assert.Equal(t, 401, result.StatusCode)
}

func TestApiGetLatest(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	sampleSubmissionData, err := generateSampleSubmissionData(
		testItems.TmpConfig.ID,
		int64(15),
		time.Now(),
		1,
		"test-aggregate",
	)
	if err != nil {
		t.Fatalf("error generating sample submission data: %v", err)
	}

	publishAndAwait(ctx, t, testItems, "test-aggregate", *sampleSubmissionData)

	result, err := request.Request[latestResponse](request.WithEndpoint(testItems.MockDal.URL+"/v2/feeds?symbols=test-aggregate"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}
	expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, sampleSubmissionData)
	if err != nil {
		t.Fatalf("error converting sample submission data to outgoing data: %v", err)
	}
	if assert.Len(t, result.Data, 1) {
		assert.Equal(t, expected.ToV2(), result.Data[0])
	}
}

func TestApiGetLatestColumnarAll(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	sampleSubmissionData, err := generateSampleSubmissionData(
		testItems.TmpConfig.ID,
		int64(15),
		time.Now(),
		1,
		"test-aggregate",
	)
	if err != nil {
		t.Fatalf("error generating sample submission data: %v", err)
	}

	publishAndAwait(ctx, t, testItems, "test-aggregate", *sampleSubmissionData)

	resp, err := request.Request[columnarResponse](request.WithEndpoint(testItems.MockDal.URL+"/v2/feeds?format=columnar"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}
	expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, sampleSubmissionData)
	if err != nil {
		t.Fatalf("error converting sample submission data to outgoing data: %v", err)
	}
	result := resp.Data
	want := expected.ToV2()
	if !assert.Len(t, result.Symbols, 1) {
		return
	}

	assert.Equal(t, want.Symbol, result.Symbols[0])
	assert.Equal(t, want.Value, result.Values[0])
	assert.Equal(t, want.AggregateTime, result.AggregateTimes[0])
	assert.Equal(t, want.Proof, result.Proofs[0])
	assert.Equal(t, want.FeedHash, result.FeedHashes[0])
	assert.Equal(t, want.Decimals, result.Decimals[0])
}

func TestApiGetLatestColumnar(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	sampleSubmissionData, err := generateSampleSubmissionData(
		testItems.TmpConfig.ID,
		int64(15),
		time.Now(),
		1,
		"test-aggregate",
	)
	if err != nil {
		t.Fatalf("error generating sample submission data: %v", err)
	}

	publishAndAwait(ctx, t, testItems, "test-aggregate", *sampleSubmissionData)

	resp, err := request.Request[columnarResponse](request.WithEndpoint(testItems.MockDal.URL+"/v2/feeds?format=columnar&symbols=test-aggregate"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}
	expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, sampleSubmissionData)
	if err != nil {
		t.Fatalf("error converting sample submission data to outgoing data: %v", err)
	}
	result := resp.Data
	want := expected.ToV2()
	if !assert.Len(t, result.Symbols, 1) {
		return
	}

	assert.Equal(t, want.Symbol, result.Symbols[0])
	assert.Equal(t, want.Value, result.Values[0])
	assert.Equal(t, want.AggregateTime, result.AggregateTimes[0])
	assert.Equal(t, want.Proof, result.Proofs[0])
	assert.Equal(t, want.FeedHash, result.FeedHashes[0])
	assert.Equal(t, want.Decimals, result.Decimals[0])
}

type symbolsResponse struct {
	Data []string `json:"data"`
}

type latestResponse struct {
	Data    []common.FeedV2 `json:"data"`
	Missing []string        `json:"missing"`
}

type columnarResponse struct {
	Data apiv2.ColumnarV2 `json:"data"`
}

// subscribeMsg is a /v2/ws SUBSCRIBE request for symbols.
func subscribeMsg(symbols ...string) map[string]any {
	return map[string]any{"id": 1, "method": "SUBSCRIBE", "params": symbols}
}

// wsEvent returns the data of a /v2/ws snapshot or update message; false for
// replies.
func wsEvent(t *testing.T, sample any) (common.FeedV2, bool) {
	t.Helper()
	msg, ok := sample.(map[string]any)
	if !ok {
		t.Fatalf("unexpected websocket message: %v", sample)
	}
	event, err := wsfcommon.MessageToStruct[common.EventV2](msg)
	if err != nil {
		t.Fatalf("error converting websocket message to struct: %v", err)
	}
	if event.Event == "" {
		return common.FeedV2{}, false
	}
	return event.Data, true
}

// awaitWSSubmission re-publishes freshly-timestamped data for `name` and reads ch until a data
// message for that symbol arrives (or the deadline passes); replies are skipped. The collector
// subscribes to redis and the hub registers websocket subscriptions asynchronously, and a push
// happens only once per unique timestamp, so surviving a push that lands before those
// subscriptions are ready requires retrying with a fresh timestamp — a single publish + a blocking
// read otherwise hangs forever.
func awaitWSSubmission(ctx context.Context, t *testing.T, testItems *TestItems, ch chan any, name string) common.FeedV2 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := generateSampleSubmissionData(testItems.TmpConfig.ID, int64(15), time.Now(), 1, name)
		if err != nil {
			t.Fatalf("error generating sample submission data: %v", err)
		}
		if err := testPublishData(ctx, name, *data); err != nil {
			t.Fatalf("error publishing sample submission data: %v", err)
		}
		wait := time.After(300 * time.Millisecond)
	read:
		for {
			select {
			case sample := <-ch:
				if result, ok := wsEvent(t, sample); ok {
					return result
				}
			case <-wait:
				break read
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("did not receive a websocket submission for %q within timeout", name)
		}
	}
}

func TestApiWebsocket(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	headers := map[string]string{"X-API-Key": testItems.ApiKey}

	t.Run("test subscription", func(t *testing.T) {

		conn, err := wss.NewWebsocketHelper(ctx, wss.WithEndpoint(testItems.MockDal.URL+"/v2/ws"), wss.WithRequestHeaders(headers))
		if err != nil {
			t.Fatalf("error creating websocket helper: %v", err)
		}

		err = conn.Dial(ctx)
		if err != nil {
			t.Fatalf("error dialing websocket: %v", err)
		}

		err = conn.Write(ctx, subscribeMsg("test-aggregate"))
		if err != nil {
			t.Fatalf("error subscribing to websocket: %v", err)
		}

		ch := make(chan any, 16)
		go conn.Read(ctx, ch)

		result := awaitWSSubmission(ctx, t, testItems, ch, "test-aggregate")
		assert.Equal(t, "test-aggregate", result.Symbol)
		assert.Equal(t, "15", result.Value)

		err = conn.Close()
		if err != nil {
			t.Fatalf("error closing websocket: %v", err)
		}
	})

	t.Run("test fail for 10+ dial", func(t *testing.T) {
		t.Skip("IP restriction will be implemented later")
		conns := []*wss.WebsocketHelper{}
		defer func() {
			for _, conn := range conns {
				err := conn.Close()
				if err != nil {
					t.Logf("error closing websocket: %v", err)
				}
			}
		}()
		for i := 0; i < 11; i++ {
			conn, err := wss.NewWebsocketHelper(ctx, wss.WithEndpoint(testItems.MockDal.URL+"/v2/ws"), wss.WithRequestHeaders(headers))
			if err != nil {
				t.Fatalf("error creating websocket helper: %v", err)
			}

			err = conn.Dial(ctx)
			if err != nil {
				t.Fatalf("error dialing websocket: %v", err)
			}

			conns = append(conns, conn)
		}
		time.Sleep(1 * time.Second)

		assert.Error(t, conns[0].IsAlive(ctx), "expected to fail due to too many connections")

	})

	t.Run("test multiconnection and multi subscriptions", func(t *testing.T) {
		const connCount = 10

		// published submissions by aggregateTime; a client is done once it
		// receives one of them unchanged (earlier data, e.g. the subscribe
		// snapshot, is skipped)
		var mu sync.Mutex
		published := map[string]common.FeedV2{}
		isPublished := func(r common.FeedV2) bool {
			mu.Lock()
			defer mu.Unlock()
			e, ok := published[r.AggregateTime]
			return ok && e == r
		}

		var ready, done sync.WaitGroup
		for i := 0; i < connCount; i++ {
			ready.Add(1)
			done.Add(1)
			go func(clientID int) {
				defer done.Done()
				markReady := sync.OnceFunc(ready.Done)
				defer markReady()

				conn, err := wss.NewWebsocketHelper(ctx, wss.WithEndpoint(testItems.MockDal.URL+"/v2/ws"), wss.WithRequestHeaders(headers))
				if err != nil {
					t.Errorf("error creating websocket helper for client %d: %v", clientID, err)
					return
				}
				if err := conn.Dial(ctx); err != nil {
					t.Errorf("error dialing websocket for client %d: %v", clientID, err)
					return
				}
				defer func() {
					if err := conn.Close(); err != nil {
						t.Errorf("error closing websocket for client %d: %v", clientID, err)
					}
				}()

				if err := conn.Write(ctx, subscribeMsg("test-aggregate")); err != nil {
					t.Errorf("error subscribing for client %d: %v", clientID, err)
					return
				}
				ch := make(chan any, 16)
				go conn.Read(ctx, ch)
				markReady()

				timeout := time.After(10 * time.Second)
				for {
					select {
					case sample := <-ch:
						msg, ok := sample.(map[string]any)
						if !ok {
							t.Errorf("unexpected message for client %d: %v", clientID, sample)
							return
						}
						event, err := wsfcommon.MessageToStruct[common.EventV2](msg)
						if err != nil {
							t.Errorf("error converting sample to struct for client %d: %v", clientID, err)
							return
						}
						if event.Event == "" { // SUBSCRIBE reply
							continue
						}
						result := event.Data
						if result.Symbol != "test-aggregate" {
							t.Errorf("unexpected data received by client %d: %v", clientID, result)
							return
						}
						if isPublished(result) {
							return
						}
					case <-timeout:
						t.Errorf("timeout waiting for message for client %d", clientID)
						return
					}
				}
			}(i)
		}
		ready.Wait()

		allDone := make(chan struct{})
		go func() { done.Wait(); close(allDone) }()

		// republish until every client got a submission: a SUBSCRIBE is
		// handled asynchronously, so the first publish may precede it
		for {
			data, err := generateSampleSubmissionData(testItems.TmpConfig.ID, int64(15), time.Now(), 1, "test-aggregate")
			if err != nil {
				t.Fatalf("error generating expected data: %v", err)
			}
			expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, data)
			if err != nil {
				t.Fatalf("error converting sample submission data to outgoing data: %v", err)
			}
			mu.Lock()
			published[expected.AggregateTime] = expected.ToV2()
			mu.Unlock()
			if err := testPublishData(ctx, "test-aggregate", *data); err != nil {
				t.Fatalf("error publishing sample submission data: %v", err)
			}
			select {
			case <-allDone:
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
	})

}

func TestApiGetHistory(t *testing.T) {
	ctx := context.Background()
	clean, testItems, err := setup(t, ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer func() {
		if cleanupErr := clean(); cleanupErr != nil {
			t.Logf("Cleanup failed: %v", cleanupErr)
		}
	}()

	now := time.Now()
	sampleSubmissionData, err := generateSampleSubmissionData(testItems.TmpConfig.ID, int64(15), now, 1, "test-aggregate")
	if err != nil {
		t.Fatalf("error generating sample submission data: %v", err)
	}
	publishAndAwait(ctx, t, testItems, "test-aggregate", *sampleSubmissionData)
	if err := testItems.History.Flush(ctx); err != nil {
		t.Fatalf("error flushing history: %v", err)
	}

	headers := map[string]string{"X-API-Key": testItems.ApiKey}
	const single = "/v2/feeds/history?symbols=test-aggregate"
	for _, path := range []string{single, "/v2/feeds/history?range=24h&step=1h"} {
		result, err := request.Request[struct {
			Data map[string]apiv2.SeriesV2 `json:"data"`
		}](request.WithEndpoint(testItems.MockDal.URL+path), request.WithHeaders(headers))
		if err != nil {
			t.Fatalf("error getting history %s: %v", path, err)
		}
		step := history.DefaultInterval
		if path != single {
			step = time.Hour
		}
		assert.Equal(t, apiv2.SeriesV2{
			Decimals: 8,
			Points:   []history.Point{{Time: now.Truncate(step).UnixMilli(), Value: "15"}},
		}, result.Data["test-aggregate"], path)
	}
}
