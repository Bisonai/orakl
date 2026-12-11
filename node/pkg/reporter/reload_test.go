package reporter

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func interval(ms int) *int { return &ms }

// newReloadApp builds reporters for configs without chain access
// (long intervals, so no job runs during the test).
func newReloadApp(t *testing.T, ctx context.Context, configs []Config) *App {
	t.Helper()
	a := NewNodeApp()
	a.mu.Lock()
	require.NoError(t, a.buildReporters(ctx, configs))
	a.mu.Unlock()
	a.startReporters(ctx)
	return a
}

func groupPairs(a *App) map[int][]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[int][]string{}
	for i, r := range a.groups {
		p := r.GetPairs()
		sort.Strings(p)
		out[i] = p
	}
	return out
}

func TestApplyConfigsDiff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := newReloadApp(t, ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000)},
		{Name: "C-D", SubmitInterval: interval(60000)},
		{Name: "E-F", SubmitInterval: interval(120000)},
	})
	oldGroup := a.groups[60000]
	stoppedGroup := a.groups[120000]

	a.LatestSubmittedDataMap.Store("E-F", int64(1))
	a.Ingest("A-B", 1, time.Now(), []byte{1}, true)
	a.Ingest("E-F", 1, time.Now(), []byte{1}, true)

	// add G-H (new interval), remove E-F (its interval goes away), keep A-B, C-D
	err := a.applyConfigs(ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000)},
		{Name: "C-D", SubmitInterval: interval(60000)},
		{Name: "G-H", SubmitInterval: interval(180000)},
	})
	require.NoError(t, err)

	assert.Equal(t, map[int][]string{60000: {"A-B", "C-D"}, 180000: {"G-H"}}, groupPairs(a))
	assert.Same(t, oldGroup, a.groups[60000], "unchanged group must be kept, not recreated")
	select {
	case <-stoppedGroup.stop:
	default:
		t.Fatal("group without pairs must be stopped")
	}
	dev := a.deviation.GetPairs()
	sort.Strings(dev)
	assert.Equal(t, []string{"A-B", "C-D", "G-H"}, dev)
	assert.Len(t, a.Reporters, 3)

	_, ok := a.LatestSubmittedDataMap.Load("E-F")
	assert.False(t, ok)
	_, ok = a.LatestDataMap.Load("E-F")
	assert.False(t, ok)

	_, ok = a.local.leaders.Load("E-F")
	assert.False(t, ok, "removed pair keeps its leadership")
	_, ok = a.LatestDataMap.Load("A-B")
	assert.True(t, ok, "unchanged pair lost its data")
	leader, _ := a.local.leaders.Load("A-B")
	assert.Equal(t, true, leader)

	// move C-D to the 180s group
	err = a.applyConfigs(ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000)},
		{Name: "C-D", SubmitInterval: interval(180000)},
		{Name: "G-H", SubmitInterval: interval(180000)},
	})
	require.NoError(t, err)
	assert.Equal(t, map[int][]string{60000: {"A-B"}, 180000: {"C-D", "G-H"}}, groupPairs(a))

	// same content: no-op
	reporters := append([]*Reporter(nil), a.Reporters...)
	require.NoError(t, a.applyConfigs(ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000)},
		{Name: "C-D", SubmitInterval: interval(180000)},
		{Name: "G-H", SubmitInterval: interval(180000)},
	}))
	assert.Equal(t, len(reporters), len(a.Reporters))
	for i := range reporters {
		assert.Same(t, reporters[i], a.Reporters[i])
	}
}

func TestPruneSubmitted(t *testing.T) {
	r := &Reporter{LatestSubmittedDataMap: new(sync.Map), Pairs: []string{"A-B"}}
	r.LatestSubmittedDataMap.Store("A-B", int64(1))
	r.LatestSubmittedDataMap.Store("REMOVED", int64(1))
	r.pruneSubmitted()
	_, ok := r.LatestSubmittedDataMap.Load("A-B")
	assert.True(t, ok)
	_, ok = r.LatestSubmittedDataMap.Load("REMOVED")
	assert.False(t, ok)
}

func TestReporterStopEndsRun(t *testing.T) {
	r, err := NewReporter(context.Background(), WithConfigs([]Config{{Name: "A-B"}}), WithInterval(60000), withLocalSource(newLocalSource()))
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		r.Run(context.Background())
		close(done)
	}()
	r.Stop()
	r.Stop() // idempotent
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after Stop")
	}
}

func TestApplyConfigsIgnoresOffchain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := newReloadApp(t, ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000)},
		{Name: "C-D", SubmitInterval: interval(60000)},
	})
	a.LatestSubmittedDataMap.Store("C-D", int64(1))

	// C-D marked offchain (removed), new E-F offchain (never added)
	require.NoError(t, a.applyConfigs(ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000)},
		{Name: "C-D", SubmitInterval: interval(60000), Offchain: true},
		{Name: "E-F", SubmitInterval: interval(60000), Offchain: true},
	}))

	assert.Equal(t, map[int][]string{60000: {"A-B"}}, groupPairs(a))
	assert.Equal(t, []string{"A-B"}, a.deviation.GetPairs())
	_, ok := a.LatestSubmittedDataMap.Load("C-D")
	assert.False(t, ok, "offchain pair must leave deviation reporting")

	// all offchain: refused, reporters kept
	require.Error(t, a.applyConfigs(ctx, []Config{{Name: "A-B", SubmitInterval: interval(60000), Offchain: true}}))
	assert.Equal(t, map[int][]string{60000: {"A-B"}}, groupPairs(a))

	// flag removed: E-F starts being submitted
	require.NoError(t, a.applyConfigs(ctx, []Config{
		{Name: "A-B", SubmitInterval: interval(60000)},
		{Name: "E-F", SubmitInterval: interval(60000)},
	}))
	assert.Equal(t, map[int][]string{60000: {"A-B", "E-F"}}, groupPairs(a))
}
