package checker

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
)

// ErrConfig marks an error only a changed environment can fix (missing or
// invalid setting). It is fatal at startup, see Run.
var ErrConfig = errors.New("invalid checker config")

var (
	errPanic   = errors.New("panic")
	errStopped = errors.New("stopped without error")
)

// Restart delays of Run. Package vars so tests can shrink them.
var (
	minBackoff = 5 * time.Second // doubled after each failure
	maxBackoff = time.Minute
	healthyRun = 10 * time.Minute // a run this long resets the delay
)

var failuresCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "orakl_sentinel_checker_failures_total",
	Help: "Times a sentinel checker (or one of its goroutines) panicked or stopped with an error; it is restarted.",
}, []string{"checker", "reason"})

func init() {
	prometheus.MustRegister(failuresCounter)
}

// Run runs start until ctx is done and restarts it with backoff whenever it
// panics or returns, so one checker cannot stop the others. Only an ErrConfig
// from the first run is returned: the caller should exit, so a broken
// deployment fails right away. The ctx passed to start ends when start returns.
// A panic in a goroutine of start is not caught: wrap it in Safe or Run.
func Run(ctx context.Context, name string, start func(context.Context) error) error {
	for _, reason := range []string{"panic", "error"} {
		failuresCounter.WithLabelValues(name, reason) // export 0, so the first failure is an increase
	}
	backoff := minBackoff
	for first := true; ; first = false {
		startedAt := time.Now()
		runCtx, cancel := context.WithCancel(ctx)
		err := Safe(name, func() error { return start(runCtx) })()
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		if first && errors.Is(err, ErrConfig) {
			return err
		}
		if err == nil {
			err = errStopped
		}
		if !errors.Is(err, errPanic) { // panics are counted by Safe
			failuresCounter.WithLabelValues(name, "error").Inc()
		}
		if time.Since(startedAt) >= healthyRun {
			backoff = minBackoff
		}
		log.Error().Err(err).Str("checker", name).Dur("retryIn", backoff).Msg("checker stopped, restarting")
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// Safe wraps fn so that a panic is logged, counted and returned as an error.
func Safe(name string, fn func() error) func() error {
	return func() (err error) {
		defer func() {
			if p := recover(); p != nil {
				failuresCounter.WithLabelValues(name, "panic").Inc()
				log.Error().Str("checker", name).Any("panic", p).Str("stack", string(debug.Stack())).Msg("checker panicked")
				err = fmt.Errorf("%w: %v", errPanic, p)
			}
		}()
		return fn()
	}
}
