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
	"bisonai.com/orakl/node/pkg/dal/hub"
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

	result, err := request.Request[[]string](request.WithEndpoint(testItems.MockDal.URL+"/symbols"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}

	assert.Greater(t, len(result), 0)
	assert.NotEmpty(t, result)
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

	result, err := request.Request[[]common.OutgoingSubmissionData](request.WithEndpoint(testItems.MockDal.URL+"/latest-data-feeds/all"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}
	expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, sampleSubmissionData)
	if err != nil {
		t.Fatalf("error converting sample submission data to outgoing data: %v", err)
	}

	assert.Greater(t, len(result), 0)
	if len(result) > 0 {
		assert.Equal(t, *expected, result[0])
	}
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

	result, err := request.RequestRaw(request.WithEndpoint(testItems.MockDal.URL + "/latest-data-feeds/test-aggregate"))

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

	result, err := request.Request[[]common.OutgoingSubmissionData](request.WithEndpoint(testItems.MockDal.URL+"/latest-data-feeds/test-aggregate"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}
	expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, sampleSubmissionData)
	if err != nil {
		t.Fatalf("error converting sample submission data to outgoing data: %v", err)
	}
	assert.Equal(t, *expected, result[0])
}

func TestApiGetLatestTransposeAll(t *testing.T) {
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

	result, err := request.Request[apiv2.BulkResponse](request.WithEndpoint(testItems.MockDal.URL+"/latest-data-feeds/transpose/all"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}
	expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, sampleSubmissionData)
	if err != nil {
		t.Fatalf("error converting sample submission data to outgoing data: %v", err)
	}
	assert.NotNil(t, result)

	assert.Equal(t, expected.Symbol, result.Symbols[0])
	assert.Equal(t, expected.Value, result.Values[0])
	assert.Equal(t, expected.AggregateTime, result.AggregateTimes[0])
	assert.Equal(t, expected.Proof, result.Proofs[0])
	assert.Equal(t, expected.FeedHash, result.FeedHashes[0])
	assert.Equal(t, expected.Decimals, result.Decimals[0])
}

func TestApiGetLatestTranspose(t *testing.T) {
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

	result, err := request.Request[apiv2.BulkResponse](request.WithEndpoint(testItems.MockDal.URL+"/latest-data-feeds/transpose/test-aggregate"), request.WithHeaders(map[string]string{"X-API-Key": testItems.ApiKey}))
	if err != nil {
		t.Fatalf("error getting latest data: %v", err)
	}
	expected, err := testItems.Collector.IncomingDataToOutgoingData(ctx, sampleSubmissionData)
	if err != nil {
		t.Fatalf("error converting sample submission data to outgoing data: %v", err)
	}
	assert.NotNil(t, result)

	assert.Equal(t, expected.Symbol, result.Symbols[0])
	assert.Equal(t, expected.Value, result.Values[0])
	assert.Equal(t, expected.AggregateTime, result.AggregateTimes[0])
	assert.Equal(t, expected.Proof, result.Proofs[0])
	assert.Equal(t, expected.FeedHash, result.FeedHashes[0])
	assert.Equal(t, expected.Decimals, result.Decimals[0])
}

// awaitWSSubmission re-publishes freshly-timestamped data for `name` and reads ch until a submission
// message for that symbol arrives (or the deadline passes). The collector subscribes to redis and
// the hub registers websocket subscriptions asynchronously, and a push happens only once per unique
// timestamp, so surviving a push that lands before those subscriptions are ready requires retrying
// with a fresh timestamp — a single publish + a blocking read otherwise hangs forever.
func awaitWSSubmission(ctx context.Context, t *testing.T, testItems *TestItems, ch chan any, name string) common.OutgoingSubmissionData {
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
		select {
		case sample := <-ch:
			result, err := wsfcommon.MessageToStruct[common.OutgoingSubmissionData](sample.(map[string]any))
			if err != nil {
				t.Fatalf("error converting sample to struct: %v", err)
			}
			return result
		case <-time.After(300 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatalf("did not receive a websocket submission for %q within timeout", name)
			}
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

		conn, err := wss.NewWebsocketHelper(ctx, wss.WithEndpoint(testItems.MockDal.URL+"/ws"), wss.WithRequestHeaders(headers))
		if err != nil {
			t.Fatalf("error creating websocket helper: %v", err)
		}

		err = conn.Dial(ctx)
		if err != nil {
			t.Fatalf("error dialing websocket: %v", err)
		}

		err = conn.Write(ctx, hub.Subscription{
			Method: "SUBSCRIBE",
			Params: []string{"submission@test-aggregate"},
		})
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
			conn, err := wss.NewWebsocketHelper(ctx, wss.WithEndpoint(testItems.MockDal.URL+"/ws"), wss.WithRequestHeaders(headers))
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
		published := map[string]common.OutgoingSubmissionData{}
		isPublished := func(r common.OutgoingSubmissionData) bool {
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

				conn, err := wss.NewWebsocketHelper(ctx, wss.WithEndpoint(testItems.MockDal.URL+"/ws"), wss.WithRequestHeaders(headers))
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

				if err := conn.Write(ctx, hub.Subscription{Method: "SUBSCRIBE", Params: []string{"submission@test-aggregate"}}); err != nil {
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
						result, err := wsfcommon.MessageToStruct[common.OutgoingSubmissionData](sample.(map[string]any))
						if err != nil {
							t.Errorf("error converting sample to struct for client %d: %v", clientID, err)
							return
						}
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
			published[expected.AggregateTime] = *expected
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
	for _, path := range []string{"/history/test-aggregate", "/history/all?range=24h&step=1h"} {
		result, err := request.Request[map[string]history.Series](request.WithEndpoint(testItems.MockDal.URL+path), request.WithHeaders(headers))
		if err != nil {
			t.Fatalf("error getting history %s: %v", path, err)
		}
		step := history.DefaultInterval
		if path != "/history/test-aggregate" {
			step = time.Hour
		}
		assert.Equal(t, history.Series{
			Decimals: "8",
			Points:   []history.Point{{Time: now.Truncate(step).UnixMilli(), Value: "15"}},
		}, result["test-aggregate"], path)
	}
}
