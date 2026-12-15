package reporter

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	chainutils "bisonai.com/orakl/node/pkg/chain/utils"
	kaiacommon "github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/crypto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// submitRecorder stands in for the chain: each submit sends its values on
// started, then blocks until
// release gets its result.
type submitRecorder struct {
	started chan []int64
	release chan error
}

func (s *submitRecorder) submit(_ context.Context, _ string, args ...any) error {
	var values []int64
	for _, v := range args[1].([]*big.Int) {
		values = append(values, v.Int64())
	}
	s.started <- values
	return <-s.release
}

func (s *submitRecorder) next(t *testing.T) []int64 {
	t.Helper()
	select {
	case v := <-s.started:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("nothing submitted")
		return nil
	}
}

// submittingApp leads pair A-B; ingest feeds it a round with a valid proof.
func submittingApp(t *testing.T, now func() time.Time) (a *App, regular, deviation *Reporter, rec *submitRecorder, ingest func(value int64, at time.Time)) {
	t.Helper()
	pk, err := crypto.GenerateKey()
	require.NoError(t, err)
	a = NewNodeApp()
	a.local.now = now
	a.local.setWhitelist([]kaiacommon.Address{crypto.PubkeyToAddress(pk.PublicKey)})
	a.mu.Lock()
	require.NoError(t, a.buildReporters(context.Background(), []Config{{Name: "A-B", SubmitInterval: interval(60000)}}))
	a.mu.Unlock()
	regular, deviation = a.groups[60000], a.deviation
	rec = &submitRecorder{started: make(chan []int64, 10), release: make(chan error, 10)}
	regular.submit, deviation.submit = rec.submit, rec.submit
	ingest = func(value int64, at time.Time) {
		sig, err := chainutils.MakeValueSignature(value, at.UnixMilli(), "A-B", pk)
		require.NoError(t, err)
		a.Ingest("A-B", value, at, sig, true)
	}
	return a, regular, deviation, rec, ingest
}

func run(job func() error) chan error {
	done := make(chan error, 1)
	go func() { done <- job() }()
	return done
}

func TestPendingDeviation(t *testing.T) {
	for _, first := range []string{"deviation", "regular"} {
		t.Run(first+" submission pending", func(t *testing.T) {
			now := time.UnixMilli(1_700_000_000_000)
			a, regular, deviation, rec, ingest := submittingApp(t, func() time.Time { return now })
			a.LatestSubmittedDataMap.Store("A-B", int64(100))
			ingest(120, now)

			job := deviation.Job
			if first == "regular" {
				job = regular.Job
			}
			done := run(job)
			assert.Equal(t, []int64{120}, rec.next(t))

			// next ticks, newer round of the same move, tx not mined yet
			ingest(121, now.Add(time.Second))
			require.NoError(t, deviation.Job())
			require.NoError(t, deviation.Job())
			assert.Empty(t, rec.started, "same move submitted again")

			// another move doesn't wait for the pending tx
			ingest(150, now.Add(2*time.Second))
			doneSecond := run(deviation.Job)
			assert.Equal(t, []int64{150}, rec.next(t))

			rec.release <- nil
			rec.release <- nil
			require.NoError(t, <-done)
			require.NoError(t, <-doneSecond)
			got, _ := a.LatestSubmittedDataMap.Load("A-B")
			assert.Equal(t, int64(150), got, "newest value kept whichever ends last")
		})
	}
}

func TestFailedDeviationRetried(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	_, regular, deviation, rec, ingest := submittingApp(t, func() time.Time { return now })
	rec.release <- nil
	ingest(100, now)
	require.NoError(t, regular.Job())
	rec.next(t)

	ingest(120, now.Add(time.Second))
	rec.release <- errors.New("reverted")
	require.Error(t, deviation.Job())
	rec.next(t)

	require.NoError(t, deviation.Job())
	assert.Empty(t, rec.started, "retried before deviationRetryInterval")

	now = now.Add(deviationRetryInterval)
	rec.release <- nil
	require.NoError(t, deviation.Job())
	assert.Equal(t, []int64{120}, rec.next(t))

	require.NoError(t, deviation.Job())
	assert.Empty(t, rec.started, "submitted again after success")
}

// Every interval submits the pair, also right after or during a deviation
// submission.
func TestRegularNeverSkipped(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	a, regular, deviation, rec, ingest := submittingApp(t, func() time.Time { return now })
	a.LatestSubmittedDataMap.Store("A-B", int64(100))
	ingest(120, now)
	done := run(deviation.Job)
	rec.next(t)
	doneRegular := run(regular.Job)
	assert.Equal(t, []int64{120}, rec.next(t))
	rec.release <- nil
	rec.release <- nil
	require.NoError(t, <-done)
	require.NoError(t, <-doneRegular)
}

// Only the failed batch of a report is retried.
func TestBatchesFinishSeparately(t *testing.T) {
	a := NewNodeApp()
	var configs []Config
	pairs := map[string]SubmissionData{}
	for i := range MAX_REPORT_BATCH_SIZE + 1 {
		name := fmt.Sprintf("P%d-B", i)
		configs = append(configs, Config{Name: name, SubmitInterval: interval(60000)})
		pairs[name] = SubmissionData{Symbol: name, Value: 120, AggregateTime: 2000}
	}
	r, err := a.newReporter(context.Background(), 60000, configs, ReportJob)
	require.NoError(t, err)
	old := map[string]SubmissionData{}
	for name := range pairs {
		old[name] = SubmissionData{Symbol: name, Value: 100, AggregateTime: 1000}
	}
	a.local.submitted.start(a.LatestSubmittedDataMap, old)
	for name, data := range old {
		a.local.submitted.finish(a.LatestSubmittedDataMap, name, data, time.Now(), nil)
	}
	r.submit = func(_ context.Context, _ string, args ...any) error {
		if len(args[1].([]*big.Int)) == 1 {
			return errors.New("reverted")
		}
		return nil
	}

	a.local.submitted.start(a.LatestSubmittedDataMap, pairs)
	require.Error(t, r.report(context.Background(), pairs))
	count := map[int64]int{}
	a.LatestSubmittedDataMap.Range(func(_, v any) bool { count[v.(int64)]++; return true })
	assert.Equal(t, map[int64]int{120: MAX_REPORT_BATCH_SIZE, 100: 1}, count)
}

func TestSubmittedValues(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	failure := errors.New("failed")
	data := func(value, aggregateTime int64) SubmissionData {
		return SubmissionData{Value: value, AggregateTime: aggregateTime}
	}
	one := func(d SubmissionData) map[string]SubmissionData { return map[string]SubmissionData{"A-B": d} }

	s, latest := newSubmittedValues(), new(sync.Map)
	value := func() any { v, _ := latest.Load("A-B"); return v }

	// first submission fails: nothing to compare with
	s.start(latest, one(data(90, 500)))
	s.finish(latest, "A-B", data(90, 500), now, failure)
	assert.Nil(t, value())

	s.start(latest, one(data(100, 1000)))
	s.finish(latest, "A-B", data(100, 1000), now, nil)

	// the round was submitted between the job's comparison and its start
	assert.Empty(t, s.startDeviation(latest, one(data(100, 1000)), now))

	// two overlapping submissions fail: back to the confirmed value, not to
	// the first failed one
	assert.Len(t, s.startDeviation(latest, one(data(120, 2000)), now), 1)
	assert.Len(t, s.startDeviation(latest, one(data(150, 3000)), now), 1)
	s.finish(latest, "A-B", data(120, 2000), now, failure)
	assert.Equal(t, int64(150), value(), "older failure must not touch the newer submission")
	s.finish(latest, "A-B", data(150, 3000), now, failure)
	assert.Equal(t, int64(100), value())
}
