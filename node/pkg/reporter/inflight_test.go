package reporter

import (
	"context"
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
// started, then blocks until release gets a token.
type submitRecorder struct {
	started chan []int64
	release chan struct{}
}

func (s *submitRecorder) submit(_ context.Context, _ string, args ...any) error {
	var values []int64
	for _, v := range args[1].([]*big.Int) {
		values = append(values, v.Int64())
	}
	s.started <- values
	<-s.release
	return nil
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

// inflightApp leads pair A-B; ingest feeds it a round with a valid proof.
func inflightApp(t *testing.T, now func() time.Time) (a *App, regular, deviation *Reporter, rec *submitRecorder, ingest func(value int64, at time.Time)) {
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
	rec = &submitRecorder{started: make(chan []int64, 10), release: make(chan struct{}, 10)}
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

func TestDeviationNotSubmittedTwice(t *testing.T) {
	for _, first := range []string{"deviation", "regular"} {
		t.Run("while "+first+" submission in flight", func(t *testing.T) {
			now := time.UnixMilli(1_700_000_000_000)
			a, regular, deviation, rec, ingest := inflightApp(t, func() time.Time { return now })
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

			rec.release <- struct{}{}
			require.NoError(t, <-done)
			require.NoError(t, deviation.Job())
			assert.Empty(t, rec.started, "121 is within the threshold of 120")

			// a new move is submitted
			ingest(150, now.Add(2*time.Second))
			rec.release <- struct{}{}
			require.NoError(t, deviation.Job())
			assert.Equal(t, []int64{150}, rec.next(t))
		})
	}
}

func TestRegularSubmitsWhileDeviationInFlight(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	a, regular, deviation, rec, ingest := inflightApp(t, func() time.Time { return now })
	a.LatestSubmittedDataMap.Store("A-B", int64(100))
	ingest(120, now)
	done := run(deviation.Job)
	rec.next(t)

	ingest(121, now.Add(time.Second))
	doneRegular := run(regular.Job)
	assert.Equal(t, []int64{121}, rec.next(t))

	rec.release <- struct{}{}
	rec.release <- struct{}{}
	require.NoError(t, <-done)
	require.NoError(t, <-doneRegular)
	got, _ := a.LatestSubmittedDataMap.Load("A-B")
	assert.Equal(t, int64(121), got, "newest value kept whichever ends last")
	assert.Empty(t, a.local.inflight.reports)
}

func TestInflightClaim(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	pairs := map[string]SubmissionData{"A-B": {}, "C-D": {}}

	f := newInflight()
	done := f.add(map[string]SubmissionData{"A-B": {}}, now)
	busy := f.pairs(now)
	assert.Contains(t, busy, "A-B")

	// ended after busy was read: its stored value may not have been seen
	done()
	claimed, doneClaim := f.claim(pairs, busy, now)
	assert.Equal(t, map[string]SubmissionData{"C-D": {}}, claimed)

	claimed, _ = f.claim(pairs, nil, now)
	assert.Equal(t, map[string]SubmissionData{"A-B": {}}, claimed, "C-D is being submitted")
	doneClaim()

	// the second claim never ends (hung call): released after inflightMaxAge
	assert.Contains(t, f.pairs(now.Add(inflightMaxAge)), "A-B")
	assert.Empty(t, f.pairs(now.Add(inflightMaxAge+time.Second)))
}

func TestStoreSubmittedKeepsNewest(t *testing.T) {
	f, submitted := newInflight(), new(sync.Map)
	f.storeSubmitted(submitted, "A-B", 2, 2000)
	f.storeSubmitted(submitted, "A-B", 1, 1000)
	got, _ := submitted.Load("A-B")
	assert.Equal(t, int64(2), got)
}
