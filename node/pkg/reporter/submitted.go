package reporter

import (
	"sync"
	"time"
)

// failedValueKept is how long a failed submission still counts as the last
// submitted value. It spaces out retries of a submission that keeps failing,
// and gives a tx not mined in time a chance to still land.
const failedValueKept = 10 * time.Second

// pendingValueKept is the same for a pending submission, counted from its
// start, so one that hangs can't hold back the retry. One that doesn't hang
// ends sooner (delegator and mining are waited for 10 s each at most).
const pendingValueKept = 30 * time.Second

// submittedValues derives the last submitted value of each pair, which the
// deviation job compares with; shared by all reporters of the node.
//
// A value counts from the start of its submission, so later ticks don't submit
// the same move again while the tx is pending, but do submit a further move. A
// failed one stops counting after failedValueKept; the pair then goes back to
// its previous value and the move is retried.
type submittedValues struct {
	mu     sync.Mutex
	nextID uint64
	pairs  map[string]*pairSubmissions
}

type pairSubmissions struct {
	confirmed *submittedValue
	// submissions pending or failed, by id (see start)
	attempts map[uint64]*submittedValue
}

type submittedValue struct {
	value         int64
	aggregateTime int64
	startedAt     time.Time
	failedAt      time.Time // zero: pending or confirmed
}

func newSubmittedValues() *submittedValues {
	return &submittedValues{pairs: map[string]*pairSubmissions{}}
}

// counts reports whether an attempt still counts as submitted at now.
func (v *submittedValue) counts(now time.Time) bool {
	if v.failedAt.IsZero() {
		return now.Sub(v.startedAt) < pendingValueKept
	}
	return now.Sub(v.failedAt) < failedValueKept
}

// last returns the newest value that counts at now, by round; overlapping
// submissions can end in any order. Without one it returns the newest attempt:
// the deviation job needs a value to compare with.
func (p *pairSubmissions) last(now time.Time) *submittedValue {
	last := p.confirmed
	for _, attempt := range p.attempts {
		if attempt.counts(now) && (last == nil || attempt.aggregateTime > last.aggregateTime) {
			last = attempt
		}
	}
	if last != nil {
		return last
	}
	for _, attempt := range p.attempts {
		if last == nil || attempt.aggregateTime > last.aggregateTime {
			last = attempt
		}
	}
	return last
}

// dropFailed drops failed attempts that no longer count, except last. Pending
// ones stay, they can still succeed.
func (p *pairSubmissions) dropFailed(last *submittedValue, now time.Time) {
	for id, attempt := range p.attempts {
		if attempt != last && !attempt.failedAt.IsZero() && !attempt.counts(now) {
			delete(p.attempts, id)
		}
	}
}

// refresh writes the last submitted values to latest and returns their rounds
// (AggregateTime) by pair, for startDeviation.
func (s *submittedValues) refresh(latest *sync.Map, now time.Time) map[string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	rounds := make(map[string]int64, len(s.pairs))
	for pair, p := range s.pairs {
		last := p.last(now)
		p.dropFailed(last, now)
		latest.Store(pair, last.value)
		rounds[pair] = last.aggregateTime
	}
	return rounds
}

// start records pairs as submitted and returns the id to finish them with.
func (s *submittedValues) start(pairs map[string]SubmissionData, now time.Time) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startLocked(pairs, now)
}

func (s *submittedValues) startLocked(pairs map[string]SubmissionData, now time.Time) uint64 {
	s.nextID++
	for pair, data := range pairs {
		p, ok := s.pairs[pair]
		if !ok {
			p = &pairSubmissions{attempts: map[uint64]*submittedValue{}}
			s.pairs[pair] = p
		}
		p.attempts[s.nextID] = &submittedValue{value: data.Value, aggregateTime: data.AggregateTime, startedAt: now}
	}
	return s.nextID
}

// startDeviation is start for the deviation job. It leaves out pairs submitted
// since rounds was read by refresh: their comparison is outdated, the next tick
// repeats it.
func (s *submittedValues) startDeviation(pairs map[string]SubmissionData, rounds map[string]int64, now time.Time) (map[string]SubmissionData, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]SubmissionData, len(pairs))
	for pair, data := range pairs {
		if p, ok := s.pairs[pair]; ok && p.last(now).aggregateTime != rounds[pair] {
			continue
		}
		result[pair] = data
	}
	return result, s.startLocked(result, now)
}

// finish records how submission id of pairs ended.
func (s *submittedValues) finish(id uint64, pairs []string, now time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pair := range pairs {
		p, ok := s.pairs[pair]
		if !ok {
			continue
		}
		attempt, ok := p.attempts[id]
		if !ok {
			continue // superseded by a newer confirmed value
		}
		if err != nil {
			attempt.failedAt = now
			continue
		}
		delete(p.attempts, id)
		if p.confirmed != nil && p.confirmed.aggregateTime > attempt.aggregateTime {
			continue
		}
		p.confirmed = attempt
		for other, a := range p.attempts {
			if a.aggregateTime <= attempt.aggregateTime {
				delete(p.attempts, other)
			}
		}
	}
}
