package websocketchainreader

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
	"bisonai.com/orakl/node/pkg/metrics"
	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"github.com/kaiachain/kaia"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const readFunction = "function value() external view returns (uint256)"

type callClient struct {
	utils.ClientInterface
	err error
}

func (c *callClient) CallContract(ctx context.Context, _ kaia.CallMsg, _ *big.Int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return make([]byte, 32), c.err
}

func lastRead(t *testing.T, chain string) (float64, bool) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != metricnames.ChainLastReadTimestamp {
			continue
		}
		for _, m := range f.GetMetric() {
			if m.GetLabel()[0].GetValue() == chain {
				return m.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

func TestReadContractOnceRecordsLastRead(t *testing.T) {
	cl := &callClient{err: errors.New("unreachable")}
	c := &ChainReader{BaseClient: cl, reads: metrics.NewChainReads()}
	c.ActivateMetrics()
	// leaves no series behind for later tests
	t.Cleanup(metrics.NewChainReads().Activate)

	read := func(ctx context.Context) error {
		_, err := c.ReadContractOnce(ctx, Base, testAddress, readFunction)
		return err
	}
	// so that two timestamps differ
	tick := func() { time.Sleep(time.Millisecond) }

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, read(cancelled))
	_, ok := lastRead(t, "base")
	assert.False(t, ok, "a cancelled read is not an attempt")

	// a timed out read is one
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now())
	defer cancelExpired()
	require.Error(t, read(expired))
	first, ok := lastRead(t, "base")
	require.True(t, ok)

	tick()
	require.Error(t, read(context.Background()))
	v, _ := lastRead(t, "base")
	assert.Equal(t, first, v, "a failed read advanced the time")

	tick()
	cl.err = nil
	require.NoError(t, read(context.Background()))
	v, _ = lastRead(t, "base")
	assert.Greater(t, v, first)
	_, ok = lastRead(t, "kaia")
	assert.False(t, ok)
}

func TestBlockchainTypeString(t *testing.T) {
	for chainType, want := range map[BlockchainType]string{
		Kaia: "kaia", Ethereum: "ethereum", BSC: "bsc", Polygon: "polygon", Base: "base", Arbitrum: "arbitrum",
	} {
		assert.Equal(t, want, chainType.String())
	}
}

// cancellingClient cancels the read's context while the call is in flight, but
// still answers.
type cancellingClient struct {
	callClient
	cancel context.CancelFunc
}

func (c *cancellingClient) CallContract(ctx context.Context, msg kaia.CallMsg, blockNumber *big.Int) ([]byte, error) {
	result, err := c.callClient.CallContract(ctx, msg, blockNumber)
	c.cancel()
	return result, err
}

// A chain whose last feed is gone loses its series, also when a read that was
// in flight finishes after its fetcher was stopped.
func TestRetainMetricsDropsUnusedChains(t *testing.T) {
	c := &ChainReader{
		BaseClient:         &callClient{},
		ChainIdToChainType: map[string]BlockchainType{baseChainId: Base},
		reads:              metrics.NewChainReads(),
	}
	c.ActivateMetrics()
	t.Cleanup(metrics.NewChainReads().Activate)

	_, err := c.ReadContractOnce(context.Background(), Base, testAddress, readFunction)
	require.NoError(t, err)
	c.RetainMetrics([]string{baseChainId, "unknown"})
	_, ok := lastRead(t, "base")
	require.True(t, ok)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.BaseClient = &cancellingClient{cancel: func() {
		cancel()
		c.RetainMetrics(nil)
	}}
	_, err = c.ReadContractOnce(ctx, Base, testAddress, readFunction)
	require.NoError(t, err)
	_, ok = lastRead(t, "base")
	assert.False(t, ok)
}
