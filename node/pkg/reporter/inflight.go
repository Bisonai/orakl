package reporter

import (
	"sync"
	"time"
)

// inflightMaxAge ends the wait for a submission that never returns, so it
// can't block its pairs' deviation submissions for good. A normal one ends
// well within it (mining is waited for 10 s at most).
const inflightMaxAge = 30 * time.Second

// inflight tracks pairs being submitted, shared by all reporters of the node.
// A pair's last submitted value is stored only once its tx is done; until then
// the deviation job would see the same move again and submit it twice.
type inflight struct {
	mu      sync.Mutex
	nextID  uint64
	reports map[uint64]inflightReport
	// AggregateTime of the last submitted value stored, by pair
	storedTime map[string]int64
}

type inflightReport struct {
	start time.Time
	pairs map[string]SubmissionData
}

func newInflight() *inflight {
	return &inflight{reports: map[uint64]inflightReport{}, storedTime: map[string]int64{}}
}

// pairs returns the pairs being submitted at now.
func (f *inflight) pairs(now time.Time) map[string]struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pairsLocked(now)
}

func (f *inflight) pairsLocked(now time.Time) map[string]struct{} {
	out := map[string]struct{}{}
	for _, report := range f.reports {
		if now.Sub(report.start) > inflightMaxAge {
			continue
		}
		for pair := range report.pairs {
			out[pair] = struct{}{}
		}
	}
	return out
}

// add registers pairs as being submitted; call done once their last submitted
// values are stored.
func (f *inflight) add(pairs map[string]SubmissionData, now time.Time) (done func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addLocked(pairs, now)
}

func (f *inflight) addLocked(pairs map[string]SubmissionData, now time.Time) (done func()) {
	f.nextID++
	id := f.nextID
	f.reports[id] = inflightReport{start: now, pairs: pairs}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.reports, id)
	}
}

// claim adds and returns the pairs neither in busy nor being submitted. busy
// is the result of pairs() from before the last submitted values were read: a
// submission that ended since then made those values outdated.
func (f *inflight) claim(pairs map[string]SubmissionData, busy map[string]struct{}, now time.Time) (claimed map[string]SubmissionData, done func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	current := f.pairsLocked(now)
	claimed = make(map[string]SubmissionData, len(pairs))
	for pair, data := range pairs {
		if _, ok := busy[pair]; ok {
			continue
		}
		if _, ok := current[pair]; ok {
			continue
		}
		claimed[pair] = data
	}
	return claimed, f.addLocked(claimed, now)
}

// storeSubmitted sets a pair's last submitted value, unless a newer one is
// already stored: overlapping submissions can end out of order.
func (f *inflight) storeSubmitted(submitted *sync.Map, pair string, value, aggregateTime int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if aggregateTime < f.storedTime[pair] {
		return
	}
	f.storedTime[pair] = aggregateTime
	submitted.Store(pair, value)
}
