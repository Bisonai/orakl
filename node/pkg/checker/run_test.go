package checker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunRestartsWithBackoff(t *testing.T) {
	origMin, origMax := minBackoff, maxBackoff
	minBackoff, maxBackoff = 20*time.Millisecond, 40*time.Millisecond
	t.Cleanup(func() { minBackoff, maxBackoff = origMin, origMax })
	failuresCounter.Reset()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var starts []time.Time
	var prev context.Context
	err := Run(ctx, "test", func(runCtx context.Context) error {
		if prev != nil {
			assert.Error(t, prev.Err(), "ctx of the previous run must be done")
		}
		prev = runCtx
		starts = append(starts, time.Now())
		switch len(starts) {
		case 1:
			panic("boom")
		case 2:
			return errors.New("rpc down")
		case 3:
			return ErrConfig // fatal on the first run only
		case 4:
			return nil // a checker must not just end
		}
		cancel()
		return ctx.Err()
	})
	require.NoError(t, err)
	require.Len(t, starts, 5)
	for i, want := range []time.Duration{20, 40, 40, 40} {
		assert.GreaterOrEqual(t, starts[i+1].Sub(starts[i]), want*time.Millisecond, "delay %d", i)
	}
	assert.Equal(t, 1.0, testutil.ToFloat64(failuresCounter.WithLabelValues("test", "panic")))
	assert.Equal(t, 3.0, testutil.ToFloat64(failuresCounter.WithLabelValues("test", "error")))
}

func TestRunReturnsStartupConfigError(t *testing.T) {
	err := Run(context.Background(), "test", func(context.Context) error {
		return fmt.Errorf("%w: KEY not found", ErrConfig)
	})
	require.ErrorIs(t, err, ErrConfig)
}
