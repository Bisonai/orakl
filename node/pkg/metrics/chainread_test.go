package metrics

import (
	"testing"
	"time"

	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetChainReads(t *testing.T) {
	t.Helper()
	reset := func() {
		chainReadMetrics.mu.Lock()
		defer chainReadMetrics.mu.Unlock()
		chainReadMetrics.active = nil
		clear(chainReadMetrics.times)
	}
	reset()
	t.Cleanup(reset)
}

// chainReadSeries gathers chain -> value from the default registry.
func chainReadSeries(t *testing.T) map[string]float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	series := map[string]float64{}
	for _, f := range families {
		if f.GetName() != metricnames.ChainLastReadTimestamp {
			continue
		}
		for _, m := range f.GetMetric() {
			require.Equal(t, "rpc_chain", m.GetLabel()[0].GetName())
			series[m.GetLabel()[0].GetValue()] = m.GetGauge().GetValue()
		}
	}
	return series
}

// age sets chain's time an hour back and returns it.
func age(chain string) float64 {
	chainReadMetrics.mu.Lock()
	defer chainReadMetrics.mu.Unlock()
	old := time.Now().Add(-time.Hour)
	chainReadMetrics.times[chain] = old
	return unixSeconds(old)
}

func TestChainReads(t *testing.T) {
	resetChainReads(t)
	r := NewChainReads()
	r.Activate()
	assert.Empty(t, chainReadSeries(t), "no series before a read")

	before := unixSeconds(time.Now())
	r.Attempt("base")
	first := chainReadSeries(t)
	require.Len(t, first, 1, "only chains that are read have a series")
	assert.GreaterOrEqual(t, first["base"], before)

	old := age("base")
	r.Attempt("base")
	assert.Equal(t, old, chainReadSeries(t)["base"], "an attempt must not move the time")
	r.Success("base")
	assert.GreaterOrEqual(t, chainReadSeries(t)["base"], before)
}

func TestChainReadsRefresh(t *testing.T) {
	resetChainReads(t)
	first := NewChainReads()
	first.Activate()
	first.Attempt("base")
	first.Attempt("bsc")
	oldBase, oldBsc := age("base"), age("bsc")

	// built but not yet in use, e.g. a refresh that fails: no effect
	second := NewChainReads()
	second.Attempt("polygon")
	second.Success("base")
	assert.Equal(t, map[string]float64{"base": oldBase, "bsc": oldBsc}, chainReadSeries(t))

	// taking over: a chain still read keeps its time, the other one is gone
	second.Activate()
	second.Attempt("base")
	assert.Equal(t, map[string]float64{"base": oldBase}, chainReadSeries(t))

	// late reads of the replaced reader
	first.Attempt("bsc")
	first.Success("bsc")
	first.Success("base")
	assert.Equal(t, map[string]float64{"base": oldBase}, chainReadSeries(t))

	// activating again (stop, start) changes nothing
	second.Activate()
	assert.Equal(t, map[string]float64{"base": oldBase}, chainReadSeries(t))

	// bsc back in use after a reader that never read it: it starts afresh
	third := NewChainReads()
	third.Activate()
	before := unixSeconds(time.Now())
	third.Attempt("bsc")
	assert.GreaterOrEqual(t, chainReadSeries(t)["bsc"], before)

	// a reader without any DEX feed leaves no series
	NewChainReads().Activate()
	assert.Empty(t, chainReadSeries(t))
}

func TestChainReadsRetain(t *testing.T) {
	resetChainReads(t)
	r := NewChainReads()
	r.Activate()
	r.Attempt("base")
	r.Attempt("bsc")
	oldBase := age("base")
	age("bsc")

	// not in use: must not touch the active reader's times
	other := NewChainReads()
	other.Retain(nil)
	require.Len(t, chainReadSeries(t), 2)

	r.Retain(map[string]bool{"base": true, "kaia": true})
	assert.Equal(t, map[string]float64{"base": oldBase}, chainReadSeries(t))

	// back in use: it starts afresh
	before := unixSeconds(time.Now())
	r.Attempt("bsc")
	assert.GreaterOrEqual(t, chainReadSeries(t)["bsc"], before)
}

func TestChainReadsNil(t *testing.T) {
	resetChainReads(t)
	var r *ChainReads
	r.Activate()
	r.Attempt("base")
	r.Success("base")
	assert.Empty(t, chainReadSeries(t))
}
