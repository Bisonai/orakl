// Package submission counts reporter transactions by fee path, and why the
// delegator could not sign. A direct_fallback means the sending key (reporter,
// or old signer on rotation) paid gas instead of the fee payer, so alert on it.
//
// Kept apart from pkg/metrics, and registered only by Register (called at
// reporter/signer startup) or first use, so binaries that only import the
// chain helper (e.g. sentinel) export none of these series.
package submission

import (
	"context"
	"errors"
	"sync"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"github.com/prometheus/client_golang/prometheus"
)

// Fee paths.
const (
	// signed by the delegator: the fee payer pays gas
	PathDelegated = "delegated"
	// the delegator failed, sent as a direct tx: the sending key pays gas
	PathDirectFallback = "direct_fallback"
	// no delegator configured, sent as a direct tx
	PathDirect = "direct"
)

// Purposes.
const (
	// feed value submissions
	PurposeSubmit = "submit"
	// signer rotation (updateOracle), sent with the old signer key
	PurposeRotate = "rotate"
)

// Delegator error reasons.
const (
	// mined without a revert
	ResultOK = "ok"
	// not built, not sent, not mined in time, or reverted
	ResultFailed = "failed"
	// not mined in time, but its nonce is used: most likely slow
	ResultUnconfirmed = "unconfirmed"
)

const (
	// the request could not be built or sent, or got no response
	ReasonRequest = "request"
	// the delegator answered with a non-200 status
	ReasonHTTPStatus = "http_status"
	// the response was not a usable signed tx
	ReasonInvalidResponse = "invalid_response"
)

var (
	registerOnce sync.Once
	submissions  = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.ReporterSubmissions,
		Help: "Reporter transactions attempted (counted before broadcast), by fee path (delegated, direct_fallback, direct) and purpose (submit, rotate)",
	}, []string{metricnames.PathLabel, metricnames.PurposeLabel})
	results = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.ReporterResults,
		Help: "Finished reporter transactions, by purpose (submit, rotate) and result (ok = mined without revert, failed = not built, sent or mined in time, or reverted; unconfirmed = sent, not mined in time, but its nonce is used)",
	}, []string{metricnames.PurposeLabel, metricnames.ResultLabel})
	delegatorErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.ReporterDelegatorErrors,
		Help: "Delegator sign requests that failed, by reason (request, http_status, invalid_response) and purpose (submit, rotate)",
	}, []string{metricnames.ReasonLabel, metricnames.PurposeLabel})
	replacements = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.ReporterReplacements,
		Help: "Reporter transactions sent again with the same nonce at a higher gas price because they were outbid while waiting, by purpose (submit, rotate)",
	}, []string{metricnames.PurposeLabel})
)

// Register adds the collectors to the default registry with every series at 0,
// so a later fallback shows up in rate() and increase(). Idempotent; call it at
// startup of anything that sends, before the first send.
func Register() {
	registerOnce.Do(func() {
		prometheus.MustRegister(submissions, results, delegatorErrors, replacements)
		for _, purpose := range []string{PurposeSubmit, PurposeRotate} {
			replacements.WithLabelValues(purpose)
			for _, path := range []string{PathDelegated, PathDirectFallback, PathDirect} {
				submissions.WithLabelValues(path, purpose)
			}
			for _, result := range []string{ResultOK, ResultFailed, ResultUnconfirmed} {
				results.WithLabelValues(purpose, result)
			}
			for _, reason := range []string{ReasonRequest, ReasonHTTPStatus, ReasonInvalidResponse} {
				delegatorErrors.WithLabelValues(reason, purpose)
			}
		}
	})
}

// RecordSubmission counts one transaction attempted on path for purpose.
func RecordSubmission(path, purpose string) {
	Register()
	submissions.WithLabelValues(path, purpose).Inc()
}

// RecordReplacement counts one tx sent again at a higher gas price.
func RecordReplacement(purpose string) {
	Register()
	replacements.WithLabelValues(purpose).Inc()
}

// RecordDelegatorError counts one failed delegator sign request.
// RecordResult counts a finished transaction: ok if err is nil. A cancelled one
// (shutdown) is neither.
func RecordResult(purpose string, err error) {
	Register()
	switch {
	case err == nil:
		results.WithLabelValues(purpose, ResultOK).Inc()
	case errors.Is(err, errorSentinel.ErrChainTransactionUnconfirmed):
		results.WithLabelValues(purpose, ResultUnconfirmed).Inc()
	case !errors.Is(err, context.Canceled):
		results.WithLabelValues(purpose, ResultFailed).Inc()
	}
}

func RecordDelegatorError(reason, purpose string) {
	Register()
	delegatorErrors.WithLabelValues(reason, purpose).Inc()
}

var (
	reporterUpOnce sync.Once
	reporterUp     = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: metricnames.ReporterUp,
		Help: "1 while the in-node reporter runs and no submit interval group's submissions all fail or hang for 30 s, else 0; at 0 the node hands the feeds it leads to peers",
	})
)

// RegisterReporterUp adds the reporter up gauge to the default registry, at 0
// until SetReporterUp. Only the in-node reporter calls it, so a node without
// one exports no such series. Idempotent.
func RegisterReporterUp() {
	reporterUpOnce.Do(func() { prometheus.MustRegister(reporterUp) })
}

// SetReporterUp sets the in-node reporter up gauge.
func SetReporterUp(up bool) {
	RegisterReporterUp()
	if up {
		reporterUp.Set(1)
	} else {
		reporterUp.Set(0)
	}
}
