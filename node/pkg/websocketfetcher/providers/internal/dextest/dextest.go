// Package dextest holds the lifecycle tests shared by the DEX providers.
package dextest

import (
	"context"
	"encoding/json"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	kaia "github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	kaiacommon "github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bisonai.com/orakl/node/pkg/chain/utils"
	"bisonai.com/orakl/node/pkg/chain/websocketchainreader"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
)

const wait = 5 * time.Second

// Provider adapts one DEX provider to the shared tests.
type Provider struct {
	// Definition is a valid feed definition on chainId 8453.
	Definition string
	// SwapLog is a swap event the provider turns into a price.
	SwapLog types.Log
	// New returns the provider's run and swap subscription loops.
	New func(opts ...common.DexFetcherOption) (
		run func(context.Context, common.Feed),
		subscribe func(context.Context, common.Feed) error,
	)
}

// Words ABI-encodes static values.
func Words(values ...*big.Int) []byte {
	var out []byte
	for _, v := range values {
		out = append(out, kaiacommon.LeftPadBytes(v.Bytes(), 32)...)
	}
	return out
}

type fakeSub struct{}

func (fakeSub) Err() <-chan error { return nil }
func (fakeSub) Unsubscribe()      {}

type fakeClient struct {
	utils.ClientInterface
	calls atomic.Int32
	logs  chan chan<- types.Log
}

// CallContract answers every provider's price read: 1<<96 followed by zeros.
func (c *fakeClient) CallContract(context.Context, kaia.CallMsg, *big.Int) ([]byte, error) {
	c.calls.Add(1)
	zero := big.NewInt(0)
	return Words(new(big.Int).Lsh(big.NewInt(1), 96), zero, zero, zero, zero, zero, zero), nil
}

func (c *fakeClient) BlockNumber(context.Context) (*big.Int, error) { return big.NewInt(1), nil }

func (c *fakeClient) SubscribeFilterLogs(_ context.Context, _ kaia.FilterQuery, ch chan<- types.Log) (kaia.Subscription, error) {
	c.logs <- ch
	return fakeSub{}, nil
}

func (p Provider) setup(buffer chan *common.FeedData) (
	*fakeClient, func(context.Context, common.Feed), func(context.Context, common.Feed) error,
) {
	client := &fakeClient{logs: make(chan chan<- types.Log, 1)}
	run, subscribe := p.New(
		common.WithDexFeedDataBuffer(buffer),
		common.WithWebsocketChainReader(&websocketchainreader.ChainReader{
			BaseClient:         client,
			ChainIdToChainType: map[string]websocketchainreader.BlockchainType{"8453": websocketchainreader.Base},
			RetryPeriod:        time.Hour,
		}),
	)
	return client, run, subscribe
}

func (p Provider) feed() common.Feed {
	return common.Feed{ID: 7, Name: "test-feed", Definition: json.RawMessage(p.Definition)}
}

func start(f func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	return done
}

func receive[T any](t *testing.T, ch <-chan T, msg string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(wait):
		t.Fatal(msg)
		panic("unreachable")
	}
}

// Test checks that the provider's goroutines end on ctx cancel.
func Test(t *testing.T, p Provider) {
	t.Run("run returns while the initial price send is blocked", func(t *testing.T) {
		client, run, _ := p.setup(make(chan *common.FeedData)) // no consumer
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := start(func() { run(ctx, p.feed()) })
		require.Eventually(t, func() bool { return client.calls.Load() >= 1 }, wait, time.Millisecond)
		cancel()
		receive(t, done, "run did not return")
	})

	t.Run("run returns while the heartbeat send is blocked", func(t *testing.T) {
		t.Setenv("DEX_POLL_INTERVAL", "1ms")
		buffer := make(chan *common.FeedData, 1) // the initial price fills it
		client, run, _ := p.setup(buffer)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := start(func() { run(ctx, p.feed()) })
		require.Eventually(t, func() bool { return client.calls.Load() >= 2 }, wait, time.Millisecond)
		cancel()
		receive(t, done, "run did not return")
	})

	t.Run("subscription returns on cancel while idle", func(t *testing.T) {
		client, _, subscribe := p.setup(make(chan *common.FeedData))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := start(func() { _ = subscribe(ctx, p.feed()) })
		receive(t, client.logs, "not subscribed")
		cancel()
		receive(t, done, "subscription did not return")
	})

	t.Run("subscription emits swaps and returns while the send is blocked", func(t *testing.T) {
		buffer := make(chan *common.FeedData, 1)
		client, _, subscribe := p.setup(buffer)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := start(func() { _ = subscribe(ctx, p.feed()) })
		logs := receive(t, client.logs, "not subscribed")
		send := func() {
			t.Helper()
			select {
			case logs <- p.SwapLog:
			case <-time.After(wait):
				t.Fatal("swap log not consumed")
			}
		}

		send()
		require.Eventually(t, func() bool { return len(buffer) == 1 }, wait, time.Millisecond)
		// the reader holds one log while forwarding it, so the third send
		// succeeds only once the provider has taken the second
		send()
		send()
		cancel()
		receive(t, done, "subscription did not return")
		assert.Equal(t, int32(7), (<-buffer).FeedID)
	})
}
