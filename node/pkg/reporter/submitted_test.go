package reporter

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/helper"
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
			require.NoError(t, deviation.Job())
			got, _ := a.LatestSubmittedDataMap.Load("A-B")
			assert.Equal(t, int64(150), got, "newest value kept whichever ends last")
			assert.Empty(t, rec.started)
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
	assert.Empty(t, rec.started, "retried too early")

	now = now.Add(failedValueKept)
	rec.release <- errors.New("reverted")
	require.Error(t, deviation.Job())
	assert.Equal(t, []int64{120}, rec.next(t))

	// a further move doesn't wait
	ingest(150, now.Add(2*time.Second))
	rec.release <- nil
	require.NoError(t, deviation.Job())
	assert.Equal(t, []int64{150}, rec.next(t))

	now = now.Add(failedValueKept)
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
	old, names := map[string]SubmissionData{}, []string{}
	for name := range pairs {
		old[name] = SubmissionData{Symbol: name, Value: 100, AggregateTime: 1000}
		names = append(names, name)
	}
	now := time.Now()
	a.local.now = func() time.Time { return now }
	a.local.submitted.finish(a.local.submitted.start(old, now), names, now, nil)
	r.submit = func(_ context.Context, _ string, args ...any) error {
		if len(args[1].([]*big.Int)) == 1 {
			return errors.New("reverted")
		}
		return nil
	}

	require.Error(t, r.report(context.Background(), pairs, a.local.submitted.start(pairs, now)))
	a.local.submitted.refresh(a.LatestSubmittedDataMap, now.Add(failedValueKept))
	count := map[int64]int{}
	a.LatestSubmittedDataMap.Range(func(_, v any) bool { count[v.(int64)]++; return true })
	assert.Equal(t, map[int64]int{120: MAX_REPORT_BATCH_SIZE, 100: 1}, count)
}

// Each batch is submitted with the time of its own oldest price and its size.
func TestBatchesCarryOldestPriceTimeAndCount(t *testing.T) {
	a := NewNodeApp()
	r, err := a.newReporter(context.Background(), 60000, []Config{{Name: "P0-B", SubmitInterval: interval(60000)}}, ReportJob)
	require.NoError(t, err)
	pairs := map[string]SubmissionData{}
	for i := range MAX_REPORT_BATCH_SIZE + 7 {
		name := fmt.Sprintf("P%d-B", i)
		// all different, so the batches' oldest times differ too
		pairs[name] = SubmissionData{Symbol: name, Value: 120, AggregateTime: int64(1000 + i)}
	}
	type batch struct {
		timestamps []*big.Int
		oldest     time.Time
		ok         bool
		count      int
	}
	batches := make(chan batch, 2)
	r.submit = func(ctx context.Context, _ string, args ...any) error {
		oldest, ok := helper.OldestPrice(ctx)
		count, _ := helper.PriceCount(ctx)
		batches <- batch{args[2].([]*big.Int), oldest, ok, count}
		return nil
	}

	require.NoError(t, r.report(context.Background(), pairs, a.local.submitted.start(pairs, time.Now())))
	close(batches)
	require.Len(t, batches, 2)
	for b := range batches {
		require.True(t, b.ok, "no price time attached")
		want := b.timestamps[0].Int64()
		for _, ts := range b.timestamps {
			want = min(want, ts.Int64())
		}
		assert.Equal(t, time.UnixMilli(want), b.oldest)
		assert.Equal(t, len(b.timestamps), b.count)
	}
}

func TestSubmittedValues(t *testing.T) {
	t0 := time.UnixMilli(1_700_000_000_000)
	expired := t0.Add(failedValueKept)
	failure := errors.New("failed")
	pair := []string{"A-B"}
	one := func(value, aggregateTime int64) map[string]SubmissionData {
		return map[string]SubmissionData{"A-B": {Value: value, AggregateTime: aggregateTime}}
	}
	value := func(s *submittedValues, now time.Time) int64 {
		latest := new(sync.Map)
		s.refresh(latest, now)
		v, _ := latest.Load("A-B")
		return v.(int64)
	}
	confirmed := func() *submittedValues {
		s := newSubmittedValues()
		s.finish(s.start(one(100, 1000), t0), pair, t0, nil)
		return s
	}

	t.Run("first submission fails: still a value to compare with", func(t *testing.T) {
		s := newSubmittedValues()
		s.finish(s.start(one(90, 500), t0), pair, t0, failure)
		assert.Equal(t, int64(90), value(s, expired))
		s.finish(s.start(one(95, 600), t0), pair, t0, failure)
		assert.Equal(t, int64(95), value(s, expired))
		assert.Len(t, s.pairs["A-B"].attempts, 1, "only the newest is kept")
	})
	t.Run("overlapping submissions fail: back to the confirmed value", func(t *testing.T) {
		s := confirmed()
		first, second := s.start(one(120, 2000), t0), s.start(one(150, 3000), t0)
		s.finish(first, pair, t0, failure)
		assert.Equal(t, int64(150), value(s, expired), "second still pending")
		s.finish(second, pair, t0, failure)
		assert.Equal(t, int64(150), value(s, t0))
		assert.Equal(t, int64(100), value(s, expired))
	})
	t.Run("newer fails before older succeeds", func(t *testing.T) {
		s := confirmed()
		first, second := s.start(one(120, 2000), t0), s.start(one(150, 3000), t0)
		s.finish(second, pair, t0, failure)
		assert.Equal(t, int64(120), value(s, expired), "first still pending")
		s.finish(first, pair, expired, nil)
		assert.Equal(t, int64(120), value(s, expired))
	})
	t.Run("older fails after newer succeeded", func(t *testing.T) {
		s := confirmed()
		first, second := s.start(one(120, 2000), t0), s.start(one(150, 3000), t0)
		s.finish(second, pair, t0, nil)
		s.finish(first, pair, t0, failure)
		assert.Equal(t, int64(150), value(s, t0))
		assert.Empty(t, s.pairs["A-B"].attempts)
	})
	t.Run("submission hangs", func(t *testing.T) {
		s := confirmed()
		hung := s.start(one(120, 2000), t0)
		assert.Equal(t, int64(120), value(s, t0.Add(pendingValueKept-time.Second)))
		late := t0.Add(pendingValueKept)
		assert.Equal(t, int64(100), value(s, late), "move can be retried")
		s.finish(hung, pair, late, nil)
		assert.Equal(t, int64(120), value(s, late), "late success counts")
	})
	t.Run("same round twice, one fails", func(t *testing.T) {
		s := confirmed()
		first, second := s.start(one(120, 2000), t0), s.start(one(120, 2000), t0)
		s.finish(first, pair, t0, failure)
		assert.Equal(t, int64(120), value(s, expired))
		s.finish(second, pair, expired, nil)
		assert.Equal(t, int64(120), value(s, expired))
	})
	t.Run("submitted since the comparison: skipped", func(t *testing.T) {
		s := confirmed()
		rounds := s.refresh(new(sync.Map), t0)
		s.start(one(120, 2000), t0)
		got, _ := s.startDeviation(one(121, 3000), rounds, t0)
		assert.Empty(t, got)
		got, _ = s.startDeviation(one(150, 3000), s.refresh(new(sync.Map), t0), t0)
		assert.Len(t, got, 1)
	})
}
