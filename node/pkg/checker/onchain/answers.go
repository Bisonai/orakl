package onchain

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// answerCollector exports orakl_onchain_answer per feed with the feed's
// on-chain update time (block timestamp / latestRoundData updatedAt) as the
// sample timestamp, instead of the scrape time. A value is only replaced by
// one with an equal or newer update time, so Prometheus never receives an
// out-of-order sample for a series. Re-scraping an unchanged feed exposes the
// same (timestamp, value), which Prometheus de-duplicates.
type answerCollector struct {
	desc *prometheus.Desc

	mu    sync.Mutex
	byKey map[string]answerSample
}

type answerSample struct {
	value     float64
	updatedAt int64 // unix seconds
}

func newAnswerCollector() *answerCollector {
	return &answerCollector{
		desc: prometheus.NewDesc("orakl_onchain_answer",
			"Latest on-chain feed answer (raw integer, decimals not applied); sample timestamp = on-chain update time.",
			[]string{"name"}, nil),
		byKey: map[string]answerSample{},
	}
}

// set records the answer of feed name updated on-chain at updatedAt (unix
// seconds). Older updates than the stored one are ignored; updatedAt <= 0
// (never updated / unknown block time) is ignored.
func (c *answerCollector) set(name string, value float64, updatedAt int64) {
	if updatedAt <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.byKey[name]; ok && updatedAt < prev.updatedAt {
		return
	}
	c.byKey[name] = answerSample{value: value, updatedAt: updatedAt}
}

func (c *answerCollector) delete(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byKey, name)
}

// get returns the stored sample (for tests).
func (c *answerCollector) get(name string) (answerSample, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.byKey[name]
	return s, ok
}

func (c *answerCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *answerCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	samples := make(map[string]answerSample, len(c.byKey))
	for k, v := range c.byKey {
		samples[k] = v
	}
	c.mu.Unlock()
	for name, s := range samples {
		m, err := prometheus.NewConstMetric(c.desc, prometheus.GaugeValue, s.value, name)
		if err != nil {
			continue
		}
		ch <- prometheus.NewMetricWithTimestamp(time.Unix(s.updatedAt, 0), m)
	}
}
