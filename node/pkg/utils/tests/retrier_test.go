package tests

import (
	"context"
	"errors"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/utils/retrier"
)

func TestRetry_MaxAttemptsReached(t *testing.T) {
	// Define a mock job function that always returns an error
	mockJob := func() error {
		return errors.New("mock error")
	}

	// Define the maximum number of attempts, initial timeout, and maximum timeout
	maxAttempts := 3
	initialTimeout := time.Second
	maxTimeout := 5 * time.Second

	// Call the Retry function with the mock job and parameters
	err := retrier.Retry(mockJob, maxAttempts, initialTimeout, maxTimeout)

	// Check if the Retry function returned the expected error

	if err == nil {
		t.Error("Expected an error, but got nil")
	}
}

func TestRetry_SuccessfulJob(t *testing.T) {
	// Define a mock job function that always returns nil (no error)
	mockJob := func() error {
		return nil
	}

	// Define the maximum number of attempts, initial timeout, and maximum timeout
	maxAttempts := 3
	initialTimeout := time.Second
	maxTimeout := 5 * time.Second

	// Call the Retry function with the mock job and parameters
	err := retrier.Retry(mockJob, maxAttempts, initialTimeout, maxTimeout)

	// Check if the Retry function returned nil (no error)
	if err != nil {
		t.Errorf("Expected no error, but got: %v", err)
	}
}

func TestRetryContext_CancelStopsWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	jobErr := errors.New("mock error")
	attempts := 0
	start := time.Now()
	err := retrier.RetryContext(ctx, func() error {
		attempts++
		cancel()
		return jobErr
	}, 5, time.Minute, time.Minute)
	if !errors.Is(err, jobErr) || attempts != 1 || time.Since(start) > time.Second {
		t.Errorf("got err %v after %d attempts in %s", err, attempts, time.Since(start))
	}

	if err := retrier.RetryContext(ctx, func() error { attempts++; return nil }, 5, time.Minute, time.Minute); !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Errorf("job ran on a done ctx: err %v, %d attempts", err, attempts)
	}
}

func TestRetryContext_NoWaitAfterLastAttempt(t *testing.T) {
	attempts := 0
	start := time.Now()
	err := retrier.RetryContext(context.Background(), func() error { attempts++; return errors.New("mock error") }, 2, 10*time.Millisecond, 20*time.Millisecond)
	if err == nil || attempts != 2 {
		t.Errorf("got err %v after %d attempts", err, attempts)
	}
	if err := retrier.RetryContext(context.Background(), func() error { return errors.New("mock error") }, 1, time.Minute, time.Minute); err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("waited after the last attempt: %s", time.Since(start))
	}
}
