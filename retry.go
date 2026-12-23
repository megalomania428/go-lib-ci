// Package ci is documented in doc.go.
package ci

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// backoffDelay returns the sleep duration for the given attempt (0-indexed).
// The schedule rises by BackoffStep every BackoffStepAttempts attempts up to
// BackoffCap, then resets to BackoffInitial — giving short bursts at each
// level before backing off further. It mirrors the algorithm from the
// ai-review retry-backoff patch.
func backoffDelay(attempt int, opts *RetryOptions) time.Duration {
	step := opts.BackoffStep
	block := opts.BackoffStepAttempts
	// capBlocks is the number of rising blocks needed to reach the cap; the
	// full cycle adds one extra block of cap-level attempts before resetting.
	capBlocks := int(opts.BackoffCap / step)
	cycle := (capBlocks + 1) * block
	delay := time.Duration((attempt%cycle)/block)*step + opts.BackoffInitial
	if delay > opts.BackoffCap {
		delay = opts.BackoffCap
	}
	return delay
}

// stopRetry allows new APIs to short-circuit Retry without changing its public API.
type stopRetry struct{ error }

// retryPause asks Retry to wait a server-requested delay on top of the backoff
// sleep before the next attempt.
type retryPause struct {
	error
	delay time.Duration
}

// retryWait sleeps between attempts; tests replace it to observe the waits
// without sleeping.
var retryWait = waitRetry

// Retry runs fn, retrying on error with the block-wise backoff schedule
// (see backoffDelay) until it succeeds, ctx is done, or the cumulative wait
// would exceed MaxRetriesTime. The wait includes server-requested pauses on top
// of the backoff, while the "sleep" and "elapsed" log values count backoff only.
func Retry(
	ctx context.Context, opts RetryOptions, fn func(context.Context) error,
) error {
	applyRetryDefaults(&opts)
	// waited is charged against MaxRetriesTime and includes server pauses,
	// while the log line reports only the backoff sleeps summed in slept.
	var waited, slept time.Duration
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		lastErr := fn(ctx)
		if lastErr == nil {
			return nil
		}
		var stop *stopRetry
		if errors.As(lastErr, &stop) {
			return stop.error
		}
		var pause time.Duration
		var requested *retryPause
		if errors.As(lastErr, &requested) {
			lastErr, pause = requested.error, max(requested.delay, 0)
		}
		delay := backoffDelay(attempt, &opts)
		// A non-positive budget disables retries; otherwise stop once the
		// next sleep would push the cumulative wait past the budget. The
		// remainders are compared instead of the sum, which a huge server
		// pause would overflow into a negative wait.
		left := opts.MaxRetriesTime - waited
		if opts.MaxRetriesTime <= 0 || delay > left || pause > left-delay {
			return lastErr
		}
		// Drop pooled idle connections so the next attempt re-dials instead
		// of reusing a connection left dead by a request that hung awaiting
		// response headers.
		if opts.IdleCloser != nil {
			opts.IdleCloser.CloseIdleConnections()
		}
		logLine(opts.Stderr, fmt.Sprintf(
			"==> %s failed: %v, sleep %s, elapsed %s of %s\n",
			opts.Name, lastErr, delay, slept, opts.MaxRetriesTime,
		))
		if err := retryWait(ctx, delay+pause); err != nil {
			return err
		}
		waited += delay + pause
		slept += delay
	}
}

// waitRetry sleeps for delay and returns ctx.Err() as soon as ctx is done.
func waitRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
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
