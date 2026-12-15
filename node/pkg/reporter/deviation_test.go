package reporter

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func threshold(v float64) *float64 { return &v }

func TestDeviationThresholdFromConfig(t *testing.T) {
	var configs []Config
	require.NoError(t, json.Unmarshal([]byte(`[
		{"name": "SET", "deviationThreshold": 0.0025},
		{"name": "UNSET"},
		{"name": "ZERO", "deviationThreshold": 0},
		{"name": "NEGATIVE", "deviationThreshold": -0.01},
		{"name": "PERCENT", "deviationThreshold": 5},
		{"name": "HALF-PERCENT", "deviationThreshold": 0.5},
		{"name": "TOO-LOW", "deviationThreshold": 0.00001},
		{"name": "LOWEST", "deviationThreshold": 0.0005},
		{"name": "HIGHEST", "deviationThreshold": 0.1}
	]`), &configs))

	assert.Equal(t, map[string]float64{
		"SET":          0.0025,
		"UNSET":        DEFAULT_DEVIATION_THRESHOLD,
		"ZERO":         DEFAULT_DEVIATION_THRESHOLD,
		"NEGATIVE":     DEFAULT_DEVIATION_THRESHOLD,
		"PERCENT":      DEFAULT_DEVIATION_THRESHOLD,
		"HALF-PERCENT": DEFAULT_DEVIATION_THRESHOLD,
		"TOO-LOW":      DEFAULT_DEVIATION_THRESHOLD,
		"LOWEST":       0.0005,
		"HIGHEST":      0.1,
	}, deviationThresholds(configs))
}

func TestGetDeviatingAggregatesPerPair(t *testing.T) {
	submitted, latest := new(sync.Map), new(sync.Map)
	// every pair moved 2%
	for _, pair := range []string{"TIGHT", "WIDE", "NOT-LISTED"} {
		submitted.Store(pair, int64(100_00000000))
		latest.Store(pair, SubmissionData{Symbol: pair, Value: 102_00000000})
	}

	got := GetDeviatingAggregates(submitted, latest, map[string]float64{"TIGHT": 0.01, "WIDE": 0.03})
	assert.Len(t, got, 1)
	assert.Contains(t, got, "TIGHT")
}

func TestApplyConfigsThresholdOnlyChange(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := newReloadApp(t, ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000)},
		{Name: "C-D", SubmitInterval: interval(60000), DeviationThreshold: threshold(0.02)},
	})
	assert.Equal(t, map[string]float64{"A-B": 0.05, "C-D": 0.02}, a.deviation.getDeviationThresholds())
	group, deviation := a.groups[60000], a.deviation
	a.LatestSubmittedDataMap.Store("A-B", int64(1))

	// only A-B's threshold changes: applied without touching reporters or data
	require.NoError(t, a.applyConfigs(ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000), DeviationThreshold: threshold(0.01)},
		{Name: "C-D", SubmitInterval: interval(60000), DeviationThreshold: threshold(0.02)},
	}))
	assert.Equal(t, map[string]float64{"A-B": 0.01, "C-D": 0.02}, a.deviation.getDeviationThresholds())
	assert.Same(t, group, a.groups[60000])
	assert.Same(t, deviation, a.deviation)
	_, ok := a.LatestSubmittedDataMap.Load("A-B")
	assert.True(t, ok)
}
