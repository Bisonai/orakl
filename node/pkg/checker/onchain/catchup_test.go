package onchain

import (
	"context"
	"math/big"
	"testing"
	"time"

	kaia "github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowClient delays header reads and, when hang is set, blocks the eth_calls
// it selects until ctx is done.
type slowClient struct {
	*fakeClient
	headerDelay time.Duration
	hang        func(kaia.CallMsg) bool
}

func (s *slowClient) HeaderByNumber(ctx context.Context, n *big.Int) (*types.Header, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(s.headerDelay):
		return s.fakeClient.HeaderByNumber(ctx, n)
	}
}

func (s *slowClient) CallContract(ctx context.Context, call kaia.CallMsg, block *big.Int) ([]byte, error) {
	if s.hang != nil && s.hang(call) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.fakeClient.CallContract(ctx, call, block)
}

// 1000 blocks need ~625 ms of header reads, a poll gets 300 ms.
func TestCatchUpProgressesOverSeveralPolls(t *testing.T) {
	r, fc, btc, _ := setup(t)
	ctx := context.Background()
	require.NoError(t, r.ApplyConfigs(ctx, []Config{{Name: "TEST-BTC"}}))
	require.NoError(t, r.Poll(ctx))
	for b := uint64(101); b <= 1100; b++ {
		fc.logs = append(fc.logs, updateLog(btc, b, 0, big.NewInt(int64(b))))
	}
	fc.head = 1100
	r.client = &slowClient{fakeClient: fc, headerDelay: 5 * time.Millisecond}
	lastPollSuccessGauge.Set(42)
	before := testutil.ToFloat64(updatesCounter.WithLabelValues("TEST-BTC"))

	polls := 0
	for r.lastBlock < fc.head {
		polls++
		require.LessOrEqual(t, polls, 15, "no progress, last block %d", r.lastBlock)
		pollCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		err := r.Poll(pollCtx)
		cancel()
		if err != nil {
			assert.Equal(t, 42.0, testutil.ToFloat64(lastPollSuccessGauge), "an unfinished catch-up is not a successful poll")
		}
	}
	assert.Greater(t, polls, 1)
	assert.Equal(t, 1100.0, answerValue(t, "TEST-BTC"))
	assert.Equal(t, before+1000, testutil.ToFloat64(updatesCounter.WithLabelValues("TEST-BTC")), "each update counted once")
}

func applyWithin(t *testing.T, r *Reader, d time.Duration, configs []Config) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- r.ApplyConfigs(ctx, configs) }()
	select {
	case err := <-errCh:
		return err
	case <-time.After(d):
		t.Fatal("ApplyConfigs hangs")
		return nil
	}
}

func TestApplyConfigsHungCallTimesOut(t *testing.T) {
	configs := []Config{{Name: "TEST-BTC"}, {Name: "TEST-ETH"}}
	for _, method := range []string{"feeds", "latestRoundData"} {
		t.Run(method, func(t *testing.T) {
			r, fc, _, eth := setup(t)
			r.applyTimeout = 100 * time.Millisecond
			r.client = &slowClient{fakeClient: fc, hang: func(c kaia.CallMsg) bool {
				if method == "feeds" {
					return *c.To == r.proxy
				}
				return *c.To == eth
			}}
			require.ErrorIs(t, applyWithin(t, r, 5*time.Second, configs), context.DeadlineExceeded)

			// the reloader retries the same bundle: feeds left without a value are seeded
			r.client = fc
			require.NoError(t, applyWithin(t, r, 5*time.Second, configs))
			assert.Equal(t, 7e12, answerValue(t, "TEST-BTC"))
			assert.Equal(t, 3e11, answerValue(t, "TEST-ETH"))
		})
	}
}

func TestApplyConfigsRefusesNoFeeds(t *testing.T) {
	r, _, _, _ := setup(t)
	require.Error(t, r.ApplyConfigs(context.Background(), nil))
	require.Error(t, r.ApplyConfigs(context.Background(), []Config{{Name: "TEST-NOPE"}}), "nothing registered")

	require.NoError(t, r.ApplyConfigs(context.Background(), []Config{{Name: "TEST-BTC"}}))
	require.Error(t, r.ApplyConfigs(context.Background(), []Config{{Name: "TEST-NOPE"}}))
	assert.Len(t, r.byAddress, 1, "current feeds kept")
}

type panicClient struct{ *fakeClient }

func (panicClient) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) { panic("header") }

// A panic in a parallel RPC read is an error of the poll, not of the process.
func TestPollPanicIsError(t *testing.T) {
	r, fc, btc, _ := setup(t)
	ctx := context.Background()
	require.NoError(t, r.ApplyConfigs(ctx, []Config{{Name: "TEST-BTC"}}))
	require.NoError(t, r.Poll(ctx))
	fc.head, fc.logs = 101, []types.Log{updateLog(btc, 101, 0, big.NewInt(1))}
	r.client = panicClient{fc}
	require.Error(t, r.Poll(ctx))
	assert.Equal(t, uint64(100), r.lastBlock)

	r.deleteMetrics()
	assert.Zero(t, testutil.CollectAndCount(updatedGauge))
}
