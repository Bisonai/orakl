package dal

import (
	"github.com/prometheus/client_golang/prometheus"
)

const (
	apiLabel = "api"
	apiV1    = "v1"
	apiV2    = "v2"
)

var (
	// Every series carries api="v1" (/latest-data-feeds/all, /ws) or "v2"
	// (/v2/feeds, /v2/ws): both DAL API versions are probed while v1 exists.
	restAggregateTimestampGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "orakl_dal_check_rest_aggregate_timestamp_seconds",
		Help: "aggregateTime (Unix seconds) of the latest DAL REST entry per api and symbol.",
	}, []string{apiLabel, "symbol"})
	restDurationGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "orakl_dal_check_rest_duration_seconds",
		Help: "Duration of the last DAL REST request per api.",
	}, []string{apiLabel})
	restLastSuccessGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "orakl_dal_check_rest_last_success_timestamp_seconds",
		Help: "Unix time of the last successful DAL REST read per api.",
	}, []string{apiLabel})
	restErrorsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "orakl_dal_check_rest_errors_total",
		Help: "Failed DAL REST reads per api.",
	}, []string{apiLabel})
	restEmptyFeedsGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "orakl_dal_check_rest_empty_feeds",
		Help: "Entries with an empty field in the last DAL REST response per api.",
	}, []string{apiLabel})
	restMissingFeedsGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "orakl_dal_check_rest_missing_feeds",
		Help: "Configured symbols missing from the last DAL REST response (or with an unparseable aggregateTime) per api.",
	}, []string{apiLabel})
	wsLastPushGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "orakl_dal_check_ws_last_push_timestamp_seconds",
		Help: "Unix time the sentinel last received a new DAL WebSocket push per api and symbol (v2: update events only).",
	}, []string{apiLabel, "symbol"})
)

func init() {
	prometheus.MustRegister(
		restAggregateTimestampGauge,
		restDurationGauge,
		restLastSuccessGauge,
		restErrorsCounter,
		restEmptyFeedsGauge,
		restMissingFeedsGauge,
		wsLastPushGauge,
	)
}
