package reporter

import (
	"sync"
	"time"
)

// deviationRetryInterval is the least time from the start of a failed
// submission of a pair to its next deviation submission, so one that keeps
// failing fast (e.g. reverts) doesn't pay for a tx on every tick.
const deviationRetryInterval = 10 * time.Second

// submittedValues maintains the last submitted value of each pair, which the
// deviation job compares with; shared by all reporters of the node. A value
// counts as submitted from the start of its submission, so later ticks don't
// submit the same move again while the tx is pending, and a move away from the
// pending value is still submitted. If the submission fails, the value goes
// back to the last confirmed one and the move is retried.
type submittedValues struct {
	mu        sync.Mutex
	current   map[string]submittedValue // as in LatestSubmittedDataMap
	confirmed map[string]submittedValue
	failed    map[string]time.Time // start of the last submission, if it failed
}

type submittedValue struct {
	value         int64
	aggregateTime int64
}

func newSubmittedValues() *submittedValues {
	return &submittedValues{
		current:   map[string]submittedValue{},
		confirmed: map[string]submittedValue{},
		failed:    map[string]time.Time{},
	}
}

// start records pairs as submitted from now; finish must follow for each.
func (s *submittedValues) start(latest *sync.Map, pairs map[string]SubmissionData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for pair, data := range pairs {
		s.startLocked(latest, pair, data)
	}
}

func (s *submittedValues) startLocked(latest *sync.Map, pair string, data SubmissionData) {
	// overlapping submissions: the newest value counts
	if data.AggregateTime < s.current[pair].aggregateTime {
		return
	}
	s.current[pair] = submittedValue{data.Value, data.AggregateTime}
	latest.Store(pair, data.Value)
}

// startDeviation is start for the deviation job: it returns only the pairs to
// submit, without those whose round was submitted since the job compared
// values, or that failed less than deviationRetryInterval ago.
func (s *submittedValues) startDeviation(latest *sync.Map, pairs map[string]SubmissionData, now time.Time) map[string]SubmissionData {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]SubmissionData, len(pairs))
	for pair, data := range pairs {
		if data.AggregateTime <= s.current[pair].aggregateTime {
			continue
		}
		if failed, ok := s.failed[pair]; ok && now.Sub(failed) < deviationRetryInterval {
			continue
		}
		s.startLocked(latest, pair, data)
		result[pair] = data
	}
	return result
}

// finish records how the submission of a pair started at startedAt ended.
func (s *submittedValues) finish(latest *sync.Map, pair string, data SubmissionData, startedAt time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.failed, pair)
		if data.AggregateTime >= s.confirmed[pair].aggregateTime {
			s.confirmed[pair] = submittedValue{data.Value, data.AggregateTime}
		}
		return
	}

	s.failed[pair] = startedAt
	if s.current[pair].aggregateTime != data.AggregateTime {
		return // a newer submission has started
	}
	confirmed, ok := s.confirmed[pair]
	if !ok {
		// nothing to compare with until the next interval submission
		delete(s.current, pair)
		latest.Delete(pair)
		return
	}
	s.current[pair] = confirmed
	latest.Store(pair, confirmed.value)
}
