package bitstamp

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
)

func TestCacheVolumesExitsOnCancel(t *testing.T) {
	var calls atomic.Int64
	called := make(chan struct{}, 1)
	orig := volumeFetcher
	volumeFetcher = func(context.Context, string, map[string][]int32, *common.VolumeCacheMap) error {
		calls.Add(1)
		select {
		case called <- struct{}{}:
		default:
		}
		return nil
	}

	f := &BitstampFetcher{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.CacheVolumes(ctx)
		close(done)
	}()
	// restore only once the poller has exited, so a leaked goroutine never races the write
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
			volumeFetcher = orig
		case <-time.After(2 * time.Second):
		}
	})

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("initial volume fetch not called")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("CacheVolumes did not exit after ctx cancel")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 fetch call, got %d", got)
	}
}
