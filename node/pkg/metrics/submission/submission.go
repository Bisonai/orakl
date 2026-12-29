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
	"time"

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

// What became of a price in a mined submission.
const (
	// written to its feed
	PriceAccepted = "accepted"
	// skipped by the contract: too old when mined, not newer than the feed's
	// last one, a bad proof, or an unknown feed
	PriceSkipped = "skipped"
)

// Steps of one submission, in order. Failed ones are observed too.
const (
	// waiting for a nonce (held up while the nonce pool is reset)
	StepNonce = "nonce"
	// asking the RPC node for the gas price; once more for a direct fallback
	StepGasPrice = "gas_price"
	// building the tx without that; once more for a direct fallback
	StepBuild = "build"
	// raising the price to the market's when busy (lower bound and fee history
	// lookups, mostly cached), with a delegator only
	StepMarketPrice = "market_price"
	// the delegator signing it
	StepSign = "sign"
	// the RPC node accepting it
	StepSend = "send"
	// from accepted to the end of the wait for its receipt, incl. replacements
	StepMine = "mine"
)

// stepBuckets are fine up to 10 s: the contract skips prices older than that.
var stepBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 12, 15}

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
	stepDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    metricnames.ReporterStepDuration,
		Help:    "Duration of each step of a feed value submission (nonce, gas_price = asking the RPC node, build = without that, market_price = raising the price when busy, sign = by the delegator, send, mine = waiting for the receipt); signer rotations are not counted",
		Buckets: stepBuckets,
	}, []string{metricnames.StepLabel})
	priceAge = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    metricnames.ReporterPriceAge,
		Help:    "Age of the oldest price in a submission right before its transaction is sent; the contract skips prices that are too old when mined, without failing the transaction",
		Buckets: stepBuckets,
	})
	prices = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.ReporterPrices,
		Help: "Prices in mined, not reverted submissions, by result (accepted = the feed was updated, skipped = the contract ignored it: too old when mined, not newer than the last one, or a bad proof); prices of a failed or unconfirmed transaction are not counted",
	}, []string{metricnames.ResultLabel})
)

// Register adds the collectors to the default registry with every series at 0,
// so a later fallback shows up in rate() and increase(). Idempotent; call it at
// startup of anything that sends, before the first send.
func Register() {
	registerOnce.Do(func() {
		prometheus.MustRegister(submissions, results, delegatorErrors, replacements, stepDuration, priceAge, prices)
		for _, result := range []string{PriceAccepted, PriceSkipped} {
			prices.WithLabelValues(result)
		}
		for _, step := range []string{StepNonce, StepGasPrice, StepBuild, StepMarketPrice, StepSign, StepSend, StepMine} {
			stepDuration.WithLabelValues(step)
		}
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

// ObserveStep records how long step of a transaction took. Only feed value
// submissions are observed.
func ObserveStep(purpose, step string, took time.Duration) {
	if purpose != PurposeSubmit {
		return
	}
	Register()
	stepDuration.WithLabelValues(step).Observe(took.Seconds())
}

// ObservePriceAge records the age of the oldest price of a submission about
// to be sent.
func ObservePriceAge(age time.Duration) {
	Register()
	priceAge.Observe(age.Seconds())
}

// RecordPrices counts the prices of one mined submission.
func RecordPrices(accepted, skipped int) {
	Register()
	prices.WithLabelValues(PriceAccepted).Add(float64(accepted))
	prices.WithLabelValues(PriceSkipped).Add(float64(skipped))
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
