package metrics

// Feeds currently excluded from their local aggregate (stale or frozen
// source), read on scrape from the running local aggregators. A feed has a
// series only while excluded; the value is the unix time of the exclusion, so
// time() - value is how long it has been excluded. Marks live in the
// aggregators, which are recreated on refresh, so a refresh restarts "since".

import (
	"sync/atomic"
	"time"

	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	ExclusionStale  = "stale"
	ExclusionFrozen = "frozen"
)

var (
	feedExcludedSinceDesc = prometheus.NewDesc(metricnames.FeedExcludedSince,
		"Unix time since which a feed is excluded from its local aggregate, by reason (stale|frozen); absent while included",
		[]string{metricnames.ConfigLabel, metricnames.FeedLabel, metricnames.ReasonLabel}, nil)

	exclusionMetrics = &exclusionCollector{}
)

func init() {
	prometheus.MustRegister(exclusionMetrics)
}

// FeedExclusion is one feed excluded from its local aggregate.
type FeedExclusion struct {
	FeedLabels
	Reason string
	Since  time.Time
}

type exclusionCollector struct {
	source atomic.Pointer[func() []FeedExclusion]
}

func (c *exclusionCollector) Describe(ch chan<- *prometheus.Desc) { ch <- feedExcludedSinceDesc }

func (c *exclusionCollector) Collect(ch chan<- prometheus.Metric) {
	src := c.source.Load()
	if src == nil {
		return
	}
	for _, e := range (*src)() {
		// skip invalid label values (names come from the remote config bundle);
		// a panic in Collect would crash the node
		m, err := prometheus.NewConstMetric(feedExcludedSinceDesc, prometheus.GaugeValue,
			unixSeconds(e.Since), e.Config, e.Feed, e.Reason)
		if err != nil {
			continue
		}
		ch <- m
	}
}

// SetFeedExclusions sets the function listing excluded feeds on scrape (the
// running local aggregators); nil emits none.
func SetFeedExclusions(source func() []FeedExclusion) {
	if source == nil {
		exclusionMetrics.source.Store(nil)
		return
	}
	exclusionMetrics.source.Store(&source)
}
