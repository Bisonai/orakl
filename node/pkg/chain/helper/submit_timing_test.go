package helper

import (
	"context"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"bisonai.com/orakl/node/pkg/metrics/submission"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// estimateClient answers EstimateGas with estimate once release is closed.
type estimateClient struct {
	*chainFakeClient
	release  chan struct{}
	estimate uint64
	calls    atomic.Int32
}

func (c *estimateClient) EstimateGas(context.Context, kaia.CallMsg) (uint64, error) {
	c.calls.Add(1)
	<-c.release
	return c.estimate, nil
}

func newEstimateTest(t *testing.T, delegatorUrl string) (*ChainHelper, *estimateClient) {
	h, base := newReplaceTest(t, g(27.5), nil)
	h.delegatorUrl = delegatorUrl
	base.onSend = func(c *chainFakeClient, tx *types.Transaction) { c.mine(tx.Hash()) }
	c := &estimateClient{chainFakeClient: base, release: make(chan struct{}), estimate: 7_000_000}
	h.client = c
	return h, c
}

// A node that hangs on EstimateGas doesn't hold up a submission while its
// prices age, on any fee path.
func TestSubmitNotDelayedByGasEstimate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		delegator func(t *testing.T) string
		txType    types.TxType
	}{
		{"delegated", func(t *testing.T) string { return echoDelegator(t, nil) }, types.TxTypeFeeDelegatedSmartContractExecution},
		{"direct fallback", func(t *testing.T) string { return echoDelegator(t, func(int32) bool { return true }) }, types.TxTypeLegacyTransaction},
		{"direct", func(*testing.T) string { return "" }, types.TxTypeLegacyTransaction},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, c := newEstimateTest(t, tc.delegator(t))
			defer close(c.release)

			done := make(chan error, 1)
			go func() { done <- submitTest(h) }()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("submission waits for EstimateGas")
			}

			sent := c.sent()
			require.Len(t, sent, 1)
			assert.Equal(t, tc.txType, sent[0].Type())
			assert.Equal(t, uint64(6_000_000), sent[0].Gas())
			assert.Zero(t, c.calls.Load())
		})
	}
}

// Signer rotation still estimates, and uses an estimate above the default.
func TestRotationStillEstimatesGas(t *testing.T) {
	h, c := newEstimateTest(t, echoDelegator(t, nil))
	close(c.release)

	require.NoError(t, h.submitDelegatedFallbackDirect(context.Background(), submission.PurposeRotate, "0x1234", testSubmitFunc, big.NewInt(1)))

	sent := c.sent()
	require.Len(t, sent, 1)
	assert.Equal(t, uint64(7_000_000), sent[0].Gas())
	assert.Equal(t, int32(1), c.calls.Load())
}

// histogram returns the count and sum of a histogram, by step if step is set.
func histogram(t *testing.T, name, step string) (uint64, float64) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if step == "" || m.GetLabel()[0].GetValue() == step {
				return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
			}
		}
	}
	require.Failf(t, "series not found", "%s %s", name, step)
	return 0, 0
}

func TestSubmitObservesSteps(t *testing.T) {
	steps := []string{submission.StepNonce, submission.StepGasPrice, submission.StepBuild, submission.StepMarketPrice, submission.StepSign, submission.StepSend, submission.StepMine}
	observed := func(t *testing.T, run func()) []uint64 {
		before := make([]uint64, len(steps))
		for i, s := range steps {
			before[i], _ = histogram(t, metricnames.ReporterStepDuration, s)
		}
		run()
		diff := make([]uint64, len(steps))
		for i, s := range steps {
			n, _ := histogram(t, metricnames.ReporterStepDuration, s)
			diff[i] = n - before[i]
		}
		return diff
	}
	fail := func(int32) bool { return true }

	for _, tc := range []struct {
		name      string
		delegator func(t *testing.T) string
		purpose   string
		want      []uint64
	}{
		{"delegated", func(t *testing.T) string { return echoDelegator(t, nil) }, submission.PurposeSubmit, []uint64{1, 1, 1, 1, 1, 1, 1}},
		{"direct fallback: built twice", func(t *testing.T) string { return echoDelegator(t, fail) }, submission.PurposeSubmit, []uint64{1, 2, 2, 1, 1, 1, 1}},
		{"no delegator: nothing to sign", func(*testing.T) string { return "" }, submission.PurposeSubmit, []uint64{1, 2, 2, 0, 0, 1, 1}},
		{"rotation", func(t *testing.T) string { return echoDelegator(t, nil) }, submission.PurposeRotate, []uint64{0, 0, 0, 0, 0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, c := newEstimateTest(t, tc.delegator(t))
			close(c.release)
			assert.Equal(t, tc.want, observed(t, func() {
				require.NoError(t, h.submitDelegatedFallbackDirect(context.Background(), tc.purpose, "0x1234", testSubmitFunc, big.NewInt(1)))
			}))
		})
	}
}

// slowPriceClient's gas price lookup takes delay.
type slowPriceClient struct {
	*estimateClient
	delay time.Duration
}

func (c *slowPriceClient) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	time.Sleep(c.delay)
	return c.estimateClient.SuggestGasPrice(ctx)
}

// A slow gas price lookup shows up as its own step, not in the build.
func TestSubmitObservesGasPriceApart(t *testing.T) {
	h, c := newEstimateTest(t, echoDelegator(t, nil))
	close(c.release)
	const delay = 200 * time.Millisecond
	h.client = &slowPriceClient{c, delay}
	_, gasPrice := histogram(t, metricnames.ReporterStepDuration, submission.StepGasPrice)

	start := time.Now()
	_, build := histogram(t, metricnames.ReporterStepDuration, submission.StepBuild)
	require.NoError(t, submitTest(h))
	total := time.Since(start).Seconds()

	_, gasPriceAfter := histogram(t, metricnames.ReporterStepDuration, submission.StepGasPrice)
	_, buildAfter := histogram(t, metricnames.ReporterStepDuration, submission.StepBuild)
	assert.GreaterOrEqual(t, gasPriceAfter-gasPrice, delay.Seconds()*0.999)
	assert.LessOrEqual(t, buildAfter-build, total-delay.Seconds())
}

func TestSubmitObservesPriceAge(t *testing.T) {
	h, c := newEstimateTest(t, echoDelegator(t, nil))
	close(c.release)
	count, sum := histogram(t, metricnames.ReporterPriceAge, "")

	require.NoError(t, submitTest(h)) // no price time given: not observed
	ctx := WithOldestPrice(context.Background(), time.Now().Add(-time.Hour))
	require.NoError(t, h.SubmitDelegatedFallbackDirect(ctx, "0x1234", testSubmitFunc, big.NewInt(1)))

	countAfter, sumAfter := histogram(t, metricnames.ReporterPriceAge, "")
	assert.Equal(t, count+1, countAfter)
	assert.InDelta(t, 3600, sumAfter-sum, 60)
}
