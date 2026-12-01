package metrics

// orakl_node_config_info: one series (value 1) per loaded config with its
// category, so rules and dashboards can select pairs by asset class instead of
// by name pattern. Replaced as a whole on every fetcher init/refresh.

import (
	"sync/atomic"

	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"github.com/prometheus/client_golang/prometheus"
)

// CategoryUnknown labels configs whose bundle entry has no category.
const CategoryUnknown = "unknown"

var (
	configInfoDesc = prometheus.NewDesc(metricnames.ConfigInfo,
		"Loaded config (1) with its category: crypto, fx, equity, or unknown when the config bundle sets none",
		[]string{metricnames.NameLabel, metricnames.CategoryLabel}, nil)

	configInfoMetrics = &configInfoCollector{}
)

func init() {
	prometheus.MustRegister(configInfoMetrics)
}

type configInfoCollector struct {
	categories atomic.Pointer[map[string]string]
}

func (c *configInfoCollector) Describe(ch chan<- *prometheus.Desc) { ch <- configInfoDesc }

func (c *configInfoCollector) Collect(ch chan<- prometheus.Metric) {
	m := c.categories.Load()
	if m == nil {
		return
	}
	for name, category := range *m {
		if category == "" {
			category = CategoryUnknown
		}
		// skip invalid label values (names come from the remote config bundle)
		metric, err := prometheus.NewConstMetric(configInfoDesc, prometheus.GaugeValue, 1, name, category)
		if err != nil {
			continue
		}
		ch <- metric
	}
}

// SetConfigCategories replaces the loaded configs (name -> category; empty
// category = not set in the bundle).
func SetConfigCategories(categories map[string]string) {
	cp := make(map[string]string, len(categories))
	for k, v := range categories {
		cp[k] = v
	}
	configInfoMetrics.categories.Store(&cp)
}
