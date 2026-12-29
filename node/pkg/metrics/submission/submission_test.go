package submission

import (
	"context"
	"errors"
	"fmt"
	"testing"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordSubmission(t *testing.T) {
	counter := submissions.WithLabelValues(PathDirectFallback, PurposeSubmit)
	before := testutil.ToFloat64(counter)

	RecordSubmission(PathDirectFallback, PurposeSubmit)

	assert.Equal(t, before+1, testutil.ToFloat64(counter))
}

func TestRecordDelegatorError(t *testing.T) {
	counter := delegatorErrors.WithLabelValues(ReasonHTTPStatus, PurposeRotate)
	before := testutil.ToFloat64(counter)

	RecordDelegatorError(ReasonHTTPStatus, PurposeRotate)

	assert.Equal(t, before+1, testutil.ToFloat64(counter))
}

// After first use, every bounded series is exported (at 0 until it happens).
func TestRegisteredWithZeroSeries(t *testing.T) {
	RecordSubmission(PathDelegated, PurposeSubmit)

	n, err := testutil.GatherAndCount(prometheus.DefaultGatherer, "orakl_node_reporter_submissions_total", "orakl_node_reporter_submission_results_total", "orakl_node_reporter_delegator_errors_total", "orakl_node_reporter_prices_total")
	require.NoError(t, err)
	assert.Equal(t, 2*3+2*3+2*3+2, n)
}

func TestRecordPrices(t *testing.T) {
	accepted, skipped := prices.WithLabelValues(PriceAccepted), prices.WithLabelValues(PriceSkipped)
	acceptedBefore, skippedBefore := testutil.ToFloat64(accepted), testutil.ToFloat64(skipped)

	RecordPrices(33, 17)

	assert.Equal(t, acceptedBefore+33, testutil.ToFloat64(accepted))
	assert.Equal(t, skippedBefore+17, testutil.ToFloat64(skipped))
}

func TestRecordResult(t *testing.T) {
	ok := results.WithLabelValues(PurposeSubmit, ResultOK)
	failed := results.WithLabelValues(PurposeSubmit, ResultFailed)

	for _, tc := range []struct {
		name             string
		err              error
		okInc, failedInc float64
	}{
		{"ok", nil, 1, 0},
		{"error", errors.New("boom"), 0, 1},
		{"mine timeout", context.DeadlineExceeded, 0, 1},
		{"unconfirmed", errorSentinel.ErrChainTransactionUnconfirmed, 0, 0},
		{"cancelled", fmt.Errorf("send: %w", context.Canceled), 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			okBefore, failedBefore := testutil.ToFloat64(ok), testutil.ToFloat64(failed)
			unconfirmed := results.WithLabelValues(PurposeSubmit, ResultUnconfirmed)
			unconfirmedBefore := testutil.ToFloat64(unconfirmed)
			RecordResult(PurposeSubmit, tc.err)
			if tc.name == "unconfirmed" {
				unconfirmedBefore++
			}
			assert.Equal(t, unconfirmedBefore, testutil.ToFloat64(unconfirmed))
			assert.Equal(t, okBefore+tc.okInc, testutil.ToFloat64(ok))
			assert.Equal(t, failedBefore+tc.failedInc, testutil.ToFloat64(failed))
		})
	}
}
