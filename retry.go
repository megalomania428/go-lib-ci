// Package ci is documented in doc.go.
package ci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"time"
)

// RetryOptions controls Retry. Zero values fall back to the same defaults
// FetchURL and FetchGitHubRelease use today.
type RetryOptions struct {
	// Name labels the operation in retry log lines.
	Name string
	// BackoffOptions carries the retry/backoff schedule knobs shared with
	// DownloadOptions and FetchOptions.
	BackoffOptions
	// Stderr receives retry warnings. Defaults to os.Stderr.
	Stderr io.Writer
	// IdleCloser, when non-nil, has its idle connections closed after each
	// failed attempt so the next attempt re-dials. *http.Transport satisfies
	// this. Zero value keeps the previous behavior.
	IdleCloser closeIdler
}

// applyRetryDefaults fills the zero-value fields of opts with their documented
// defaults. It is safe to call more than once.
func applyRetryDefaults(opts *RetryOptions) {
	applyBackoffDefaults(&opts.BackoffOptions)
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
}

// backoffDelay expects positive values from applyBackoffDefaults. From attempt zero,
// the delay grows in blocks from BackoffInitial to BackoffCap, stays there for one
// extra block, then starts over.
func backoffDelay(attempt int, opts *RetryOptions) time.Duration {
	initial, step, ceiling := opts.BackoffInitial, opts.BackoffStep, opts.BackoffCap
	block := uint64(opts.BackoffStepAttempts)
	// Even a partial step above the initial delay takes a whole block.
	var rising uint64
	if ceiling > initial {
		rising = (uint64(ceiling-initial) + uint64(step) - 1) / uint64(step)
	}
	// A cycle too long for uint64 never wraps within any real number of attempts.
	cycle := uint64(math.MaxUint64)
	if hi, lo := bits.Mul64(rising+2, block); hi == 0 {
		cycle = lo
	}
	n := uint64(attempt) % cycle / block
	if n >= rising {
		return ceiling
	}
	// Below the rising count the delay stays under the cap, so it cannot overflow.
	return initial + time.Duration(n)*step
}

// stopRetry allows new APIs to short-circuit Retry without changing its public API.
type stopRetry struct{ error }

// retryUnlessCanceled marks a failure that another attempt may cure. A context
// canceled before the next attempt starts makes Retry return it as is: the
// cancellation did not cause it, and nothing is left to retry.
type retryUnlessCanceled struct{ error }

// retryPause asks Retry to wait a server-requested delay on top of the backoff
// sleep before the next attempt.
type retryPause struct {
	error
	delay time.Duration
}

// retryWait sleeps between Retry attempts and between polls of a busy apt lock;
// tests replace it to observe the waits without sleeping.
var retryWait = waitRetry

// Retry checks ctx before each attempt. In the retry log, sleep (next wait) and
// elapsed (prior waits) include server pauses added to backoff.
//
// Even if ctx is canceled, success returns nil and a failure marked as permanent
// returns the original error.
//
// A failure seen with ctx already canceled returns ctx.Err(), wrapped with the last
// independent failure if one exists, even when no budget is left.
//
// A failure marked to be kept on cancellation returns as is instead, also when ctx
// is canceled before the next attempt starts.
//
// A wait beyond the remaining MaxRetriesTime returns the original error.
//
// Otherwise Retry checks ctx before dropping idle connections and again before logging.
// On cancellation it returns ctx.Err(), wrapping it with the last independent failure
// if one exists, or the marked last failure as is.
func Retry(
	ctx context.Context, opts RetryOptions, fn func(context.Context) error,
) error {
	applyRetryDefaults(&opts)
	// waited is charged against MaxRetriesTime and includes server pauses; last
	// is the failure of the previous attempt.
	var waited time.Duration
	var last error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return retryCanceled(err, nil, last)
		}
		// The mark covers only the time before this attempt starts.
		if marked, ok := last.(*retryUnlessCanceled); ok {
			last = marked.error
		}
		err := fn(ctx)
		if err == nil {
			return nil
		}
		// A later cancellation cannot have caused this attempt to fail, even if
		// its own timeout matches the parent deadline via errors.Is.
		interrupted := ctx.Err()
		var stop *stopRetry
		if errors.As(err, &stop) {
			return stop.error
		}
		var keep *retryUnlessCanceled
		if errors.As(err, &keep) {
			if interrupted != nil {
				return keep.error
			}
			err = keep.error
		}
		var pause time.Duration
		var requested *retryPause
		if errors.As(err, &requested) {
			err, pause = requested.error, max(requested.delay, 0)
		}
		// The caller stopped the call: the budget no longer matters, and the previous
		// failure must not be lost if this attempt died of the cancellation.
		if interrupted != nil {
			return retryCanceled(interrupted, err, last)
		}
		delay := backoffDelay(attempt, &opts)
		// Adding a large server pause to the backoff could overflow into a negative wait.
		left := opts.MaxRetriesTime - waited
		if opts.MaxRetriesTime <= 0 || delay > left || pause > left-delay {
			return err
		}
		last = err
		if keep != nil {
			// The mark stays with the failure until the next attempt, so a cancellation
			// in between returns it as is.
			last = keep
		}
		if cause := ctx.Err(); cause != nil {
			return retryCanceled(cause, nil, last)
		}
		// Drop pooled idle connections so the next attempt re-dials instead
		// of reusing a connection left dead by a request that hung awaiting
		// response headers.
		if opts.IdleCloser != nil {
			opts.IdleCloser.CloseIdleConnections()
		}
		// A context canceled meanwhile means no retry: no log line and no wait.
		if cause := ctx.Err(); cause != nil {
			return retryCanceled(cause, nil, last)
		}
		logLine(opts.Stderr, fmt.Sprintf(
			"==> %s failed: %v, sleep %s, elapsed %s of %s\n",
			opts.Name, err, delay+pause, waited, opts.MaxRetriesTime,
		))
		if cause := retryWait(ctx, delay+pause); cause != nil {
			return retryCanceled(cause, nil, last)
		}
		waited += delay + pause
	}
}

// retryCanceled keeps the previous failure if cancellation itself broke the attempt.
// Wrapping both errors lets errors.Is and errors.As find either.
func retryCanceled(cause, err, last error) error {
	if err != nil && !errors.Is(err, cause) {
		last = err
	}
	var keep *retryUnlessCanceled
	if errors.As(last, &keep) {
		return keep.error
	}
	if last == nil {
		return cause
	}
	return fmt.Errorf("%w (last error: %w)", cause, last)
}

// waitRetry sleeps for delay and returns ctx.Err() as soon as ctx is done.
func waitRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	// select picks at random when both are ready; the cancellation wins.
	return ctx.Err()
}

// retry adapts the download-specific DownloadOptions to the exported Retry
// building block, preserving the historical "==> {Name}: {action} failed"
// log format used by FetchURL and FetchGitHubRelease.
func retry(
	ctx context.Context, opts *DownloadOptions, action string,
	fn func(context.Context) error,
) error {
	return Retry(ctx, RetryOptions{
		Name:           opts.Name + ": " + action,
		BackoffOptions: opts.BackoffOptions,
		Stderr:         opts.Stderr,
		IdleCloser:     transportIdleCloser(opts.HTTPClient),
	}, fn)
}
