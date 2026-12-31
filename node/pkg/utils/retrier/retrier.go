package retrier

import (
	"context"
	"crypto/rand"
	"math/big"
	"time"

	"github.com/rs/zerolog/log"
)

func Retry(job func() error, maxAttempts int, initialTimeout time.Duration, maxTimeout time.Duration) error {
	failureTimeout := initialTimeout
	var err error
	for i := 0; i < maxAttempts; i++ {
		failureTimeout = calculateJitter(failureTimeout)
		if failureTimeout > maxTimeout {
			failureTimeout = maxTimeout
		}

		err = job()
		if err != nil {
			time.Sleep(failureTimeout)
			continue
		}
		return nil
	}
	return err
}

// RetryContext is Retry whose waits stop when ctx is done, and which doesn't
// wait after the last attempt. It returns the last job error, or ctx.Err() if
// ctx was done before the first attempt.
func RetryContext(ctx context.Context, job func() error, maxAttempts int, initialTimeout time.Duration, maxTimeout time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	failureTimeout := initialTimeout
	var err error
	for i := 0; i < maxAttempts; i++ {
		if err = job(); err == nil {
			return nil
		}
		if i == maxAttempts-1 {
			break
		}
		failureTimeout = min(calculateJitter(failureTimeout), maxTimeout)
		t := time.NewTimer(failureTimeout)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
	return err
}

func calculateJitter(baseTimeout time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(100))
	if err != nil {
		log.Error().Err(err).Msg("failed to generate jitter for retry timeout")
		return baseTimeout
	}
	jitter := time.Duration(n.Int64()) * time.Millisecond
	return baseTimeout + jitter
}
