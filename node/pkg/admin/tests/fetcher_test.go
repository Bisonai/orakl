//nolint:all
package tests

import (
	"context"
	"testing"

	"bisonai.com/orakl/node/pkg/bus"
	"github.com/stretchr/testify/assert"
)

func TestFetcherStart(t *testing.T) {
	ctx := context.Background()
	cleanup, testItems, err := setup(ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer cleanup()

	channel := testItems.mb.Subscribe(bus.FETCHER)
	waitForMessage(t, channel, bus.ADMIN, bus.FETCHER, bus.START_FETCHER_APP)

	result, err := RawPostRequest(testItems.app, "/api/v1/fetcher/start", nil)
	if err != nil {
		t.Fatalf("error starting fetcher: %v", err)
	}

	assert.Equal(t, string(result), "fetcher started: true")
}

func TestFetcherStop(t *testing.T) {
	ctx := context.Background()
	cleanup, testItems, err := setup(ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer cleanup()

	channel := testItems.mb.Subscribe(bus.FETCHER)
	waitForMessage(t, channel, bus.ADMIN, bus.FETCHER, bus.STOP_FETCHER_APP)

	result, err := RawPostRequest(testItems.app, "/api/v1/fetcher/stop", nil)
	if err != nil {
		t.Fatalf("error stopping fetcher: %v", err)
	}

	assert.Equal(t, string(result), "fetcher stopped: true")
}

func TestFetcherRefresh(t *testing.T) {
	ctx := context.Background()
	cleanup, testItems, err := setup(ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer cleanup()

	channel := testItems.mb.Subscribe(bus.FETCHER)
	waitForMessage(t, channel, bus.ADMIN, bus.FETCHER, bus.REFRESH_FETCHER_APP)

	result, err := RawPostRequest(testItems.app, "/api/v1/fetcher/refresh", nil)
	if err != nil {
		t.Fatalf("error refreshing fetcher: %v", err)
	}

	assert.Equal(t, string(result), "fetcher refreshed: true")
}

func TestFetcherUpdate(t *testing.T) {
	ctx := context.Background()
	cleanup, testItems, err := setup(ctx)
	if err != nil {
		t.Fatalf("error setting up test: %v", err)
	}
	defer cleanup()

	channel := testItems.mb.Subscribe(bus.FETCHER)
	go func() {
		msg := <-channel
		if msg.Content.Command == bus.UPDATE_FETCHER_APP {
			msg.Response <- bus.MessageResponse{Success: true, Args: map[string]any{"summary": "changed: A"}}
			return
		}
		msg.Response <- bus.MessageResponse{Success: false, Args: map[string]any{"error": msg.Content.Command}}
	}()

	result, err := RawPostRequest(testItems.app, "/api/v1/fetcher/update", nil)
	if err != nil {
		t.Fatalf("error updating fetcher: %v", err)
	}

	assert.Equal(t, "fetcher updated: changed: A", string(result))
}
