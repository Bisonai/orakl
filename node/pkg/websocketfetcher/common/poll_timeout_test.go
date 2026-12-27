package common

import (
	"context"
	"testing"
	"time"
)

// Each poll read must carry a deadline (#2612).
func TestHeartbeatPoll_FetchHasDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hasDeadline := make(chan bool, 1)
	go HeartbeatPoll(ctx, time.Millisecond, "Test", 7, "test-feed",
		func(ctx context.Context) (*float64, error) {
			_, ok := ctx.Deadline()
			select {
			case hasDeadline <- ok:
			default:
			}
			return nil, nil
		},
		func(*FeedData) {},
	)
	select {
	case ok := <-hasDeadline:
		if !ok {
			t.Fatal("poll read has no deadline")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no poll")
	}
}

// A read that hangs until its context ends must not stop the next tick.
func TestHeartbeatPoll_HungFetchDoesNotStall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	emits := make(chan *FeedData, 1)
	calls := 0
	go heartbeatPoll(ctx, time.Millisecond, 10*time.Millisecond, "Test", 7, "test-feed",
		func(ctx context.Context) (*float64, error) {
			calls++
			if calls == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			v := 1.0
			return &v, nil
		},
		func(fd *FeedData) {
			select {
			case emits <- fd:
			default:
			}
		},
	)
	select {
	case <-emits:
	case <-time.After(5 * time.Second):
		t.Fatal("poll stalled on a hung read")
	}
}
