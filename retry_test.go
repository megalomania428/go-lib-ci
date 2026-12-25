package ci

// cspell:ignore synctest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func Test_retry(t *testing.T) {
	type args struct {
		ctxFn  func() context.Context
		opts   *DownloadOptions
		action string
		fn     func(context.Context) error
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		errSub  string
	}{
		{
			name: "succeeds on first attempt",
			args: args{
				ctxFn: context.Background,
				opts: &DownloadOptions{
					Stderr: io.Discard, BackoffOptions: BackoffOptions{
						MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
						BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
					},
				},
				action: "ok",
				fn:     func(context.Context) error { return nil },
			},
			wantErr: false,
		},
		{
			name: "succeeds after transient failures",
			args: args{
				ctxFn: context.Background,
				opts: &DownloadOptions{
					Stderr: io.Discard, BackoffOptions: BackoffOptions{
						MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
						BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
					},
				},
				action: "retry-ok",
				fn: func() func(context.Context) error {
					calls := 0
					return func(context.Context) error {
						calls++
						if calls < 3 {
							return errors.New("transient")
						}
						return nil
					}
				}(),
			},
			wantErr: false,
		},
		{
			name: "exhausts budget and returns last error",
			args: args{
				ctxFn: context.Background,
				opts: &DownloadOptions{
					Stderr: io.Discard, BackoffOptions: BackoffOptions{
						MaxRetriesTime: time.Millisecond, BackoffInitial: time.Millisecond,
						BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
					},
				},
				action: "always-fail",
				fn:     func(context.Context) error { return errors.New("hard fail") },
			},
			wantErr: true,
			errSub:  "hard fail",
		},
		{
			name: "already canceled context aborts before first call",
			args: args{
				ctxFn: func() context.Context {
					c, cancel := context.WithCancel(context.Background())
					cancel()
					return c
				},
				opts: &DownloadOptions{
					Stderr: io.Discard, BackoffOptions: BackoffOptions{
						MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
						BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
					},
				},
				action: "canceled",
				fn:     func(context.Context) error { return errors.New("must not run") },
			},
			wantErr: true,
			errSub:  context.Canceled.Error(),
		},
		{
			name: "context canceled during backoff sleep surfaces",
			args: args{
				ctxFn: func() context.Context {
					c, cancel := context.WithCancel(context.Background())
					time.AfterFunc(20*time.Millisecond, cancel)
					return c
				},
				opts: &DownloadOptions{
					Stderr: io.Discard, BackoffOptions: BackoffOptions{
						MaxRetriesTime: time.Minute, BackoffInitial: time.Minute,
						BackoffStep: time.Minute, BackoffCap: time.Minute,
					},
				},
				action: "cancel-during-sleep",
				fn:     func(context.Context) error { return errors.New("again") },
			},
			wantErr: true,
			errSub:  context.Canceled.Error(),
		},
		{
			name: "negative MaxRetriesTime disables retries",
			args: args{
				ctxFn: context.Background,
				opts: &DownloadOptions{
					Stderr: io.Discard, BackoffOptions: BackoffOptions{
						MaxRetriesTime: -1, BackoffInitial: time.Millisecond,
						BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
					},
				},
				action: "small-max",
				fn:     func(context.Context) error { return errors.New("fail") },
			},
			wantErr: true,
			errSub:  "fail",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := retry(tt.args.ctxFn(), tt.args.opts, tt.args.action, tt.args.fn)
			if (err != nil) != tt.wantErr {
				t.Errorf("retry() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errSub != "" && !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("retry() error = %v, want substring %q", err, tt.errSub)
			}
		})
	}
}

func TestRetryStopAndPause(t *testing.T) {
	failure := errors.New("failure")
	fast := BackoffOptions{MaxRetriesTime: 10 * time.Millisecond,
		BackoffInitial: time.Millisecond, BackoffStep: time.Millisecond,
		BackoffCap: time.Millisecond}
	tests := []struct {
		name    string
		opts    RetryOptions
		results []error
		cancel  bool
		waitErr error
		calls   int
		waits   []time.Duration
		log     string
		wantErr error
	}{
		{name: "success", results: []error{nil}, calls: 1},
		{name: "stop", results: []error{&stopRetry{failure}}, calls: 1, wantErr: failure},
		{name: "stop wins over cancellation", cancel: true,
			results: []error{&stopRetry{failure}}, calls: 1, wantErr: failure},
		{name: "cancellation beats a backoff beyond the budget", cancel: true,
			opts:    RetryOptions{BackoffOptions: BackoffOptions{MaxRetriesTime: 1}},
			results: []error{failure}, calls: 1, wantErr: context.Canceled},
		{name: "cancellation beats a server pause beyond the budget", cancel: true,
			opts:    RetryOptions{BackoffOptions: fast},
			results: []error{&retryPause{failure, fast.MaxRetriesTime}},
			calls:   1,
			wantErr: context.Canceled},
		{name: "pause and backoff exceed budget", opts: RetryOptions{
			BackoffOptions: BackoffOptions{MaxRetriesTime: 111 * time.Second,
				BackoffInitial: time.Minute, BackoffCap: time.Minute}},
			results: []error{&retryPause{failure, time.Minute}}, calls: 1, wantErr: failure},
		{name: "pause counted for later backoff", opts: RetryOptions{BackoffOptions: fast},
			results: []error{&retryPause{failure, 5 * time.Millisecond}, failure,
				&retryPause{failure, 5 * time.Millisecond}},
			calls: 3, waits: []time.Duration{6 * time.Millisecond, time.Millisecond},
			log: "==>  failed: failure, sleep 6ms, elapsed 0s of 10ms\n" +
				"==>  failed: failure, sleep 1ms, elapsed 6ms of 10ms\n",
			wantErr: failure},
		{name: "pause overflowing the wait exceeds budget",
			opts:    RetryOptions{BackoffOptions: fast},
			results: []error{&retryPause{failure, math.MaxInt64}},
			calls:   1,
			wantErr: failure},
		{name: "negative pause", opts: RetryOptions{BackoffOptions: fast},
			results: []error{&retryPause{failure, -time.Hour}, nil}, calls: 2,
			waits: []time.Duration{time.Millisecond}},
		{name: "pause canceled", opts: RetryOptions{BackoffOptions: fast},
			results: []error{&retryPause{failure, time.Millisecond}},
			waitErr: context.Canceled, calls: 1,
			waits: []time.Duration{2 * time.Millisecond}, wantErr: context.Canceled},
	}
	original := retryWait
	t.Cleanup(func() { retryWait = original })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var waits []time.Duration
			retryWait = func(_ context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return tt.waitErr
			}
			calls := 0
			log := &bytes.Buffer{}
			tt.opts.Stderr = log
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := Retry(ctx, tt.opts, func(context.Context) error {
				calls++
				if tt.cancel {
					cancel()
				}
				return tt.results[calls-1]
			})
			// A stop stays the bare failure; otherwise the cancellation wraps it.
			if tt.cancel && (!errors.Is(err, failure) || log.Len() != 0 ||
				(err == failure) != (tt.wantErr == failure)) {
				t.Errorf("Retry() = %v, log %q, want the failure and no log", err, log)
			}
			if !errors.Is(err, tt.wantErr) || (err == nil) != (tt.wantErr == nil) ||
				calls != tt.calls || fmt.Sprint(waits) != fmt.Sprint(tt.waits) {
				t.Errorf("Retry() error = %v, calls %d, waits %v, want %v, %d, %v",
					err, calls, waits, tt.wantErr, tt.calls, tt.waits)
			}
			if tt.log != "" && log.String() != tt.log {
				t.Errorf("Retry() log = %q, want %q", log.String(), tt.log)
			}
		})
	}
}

func Test_backoffDelay(t *testing.T) {
	secs := func(values ...float64) []time.Duration {
		out := make([]time.Duration, len(values))
		for i, v := range values {
			out[i] = time.Duration(v * float64(time.Second))
		}
		return out
	}
	huge := time.Duration(math.MaxInt64)
	tests := []struct {
		name string
		opts BackoffOptions
		from int
		want []time.Duration
	}{
		{name: "defaults: three per level, two blocks at the cap, then over",
			want: secs(1, 1, 1, 2, 2, 2, 3, 3, 3, 4, 4, 4, 5, 5, 5, 6, 6, 6, 7, 7, 7, 7, 7, 7,
				1, 1)},
		{name: "initial above the step keeps one extra block at the cap",
			opts: BackoffOptions{BackoffInitial: 5 * time.Second, BackoffStepAttempts: 1},
			want: secs(5, 6, 7, 7, 5, 6)},
		{name: "initial above the cap waits the cap",
			opts: BackoffOptions{BackoffInitial: 9 * time.Second, BackoffStepAttempts: 1},
			want: secs(7, 7, 7)},
		{name: "a cap between steps is held for the reaching and the extra block",
			opts: BackoffOptions{BackoffCap: 7500 * time.Millisecond, BackoffStepAttempts: 1},
			want: secs(1, 2, 3, 4, 5, 6, 7, 7.5, 7.5, 1)},
		{name: "huge values saturate at the cap",
			opts: BackoffOptions{BackoffInitial: huge, BackoffStep: huge, BackoffCap: huge},
			from: math.MaxInt, want: []time.Duration{huge}},
		{name: "a step that overflows the delay gives the cap",
			opts: BackoffOptions{BackoffInitial: time.Nanosecond,
				BackoffStep: huge/2 + time.Second, BackoffStepAttempts: 1, BackoffCap: huge},
			from: 2, want: []time.Duration{huge}},
		{name: "a block size that overflows the cycle never wraps",
			opts: BackoffOptions{BackoffStepAttempts: math.MaxInt/4 + 1}, want: secs(1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := &RetryOptions{BackoffOptions: tt.opts}
			applyRetryDefaults(opts)
			var got []time.Duration
			for i := range tt.want {
				got = append(got, backoffDelay(tt.from+i, opts))
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("backoffDelay() from %d = %v, want %v", tt.from, got, tt.want)
			}
		})
	}
}

// cancelCloser counts idle-connection drops and runs cancel, when set, on each.
type cancelCloser struct {
	calls  int
	cancel context.CancelFunc
}

func (c *cancelCloser) CloseIdleConnections() {
	c.calls++
	if c.cancel != nil {
		c.cancel()
	}
}

func TestRetryCancel(t *testing.T) {
	first := errors.New("first")
	busy := &GitHubAPIError{StatusCode: 503, Message: "busy"}
	fast := BackoffOptions{MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
		BackoffStep: time.Millisecond, BackoffCap: time.Millisecond}
	type attempt func(ctx context.Context, cancel context.CancelFunc) error
	fail := func(err error) attempt {
		return func(context.Context, context.CancelFunc) error { return err }
	}
	abort := func(ctx context.Context, cancel context.CancelFunc) error {
		cancel()
		return fmt.Errorf("aborted: %w", ctx.Err())
	}
	tests := []struct {
		name     string
		attempts []attempt
		// wait is "" for a plain wait, "cancel" to cancel in it and "cancel-late" to
		// cancel as it ends without an error.
		wait                 string
		cancelInClose        bool
		budget               time.Duration
		want                 string
		wantAPI              bool
		closes, lines, waits int
	}{
		{name: "cancel in the pause keeps the failure", attempts: []attempt{fail(busy)},
			wait: "cancel", want: "context canceled (last error: GitHub API 503: busy)",
			wantAPI: true, closes: 1, lines: 1, waits: 1},
		{name: "cancel in the second attempt keeps the first failure",
			attempts: []attempt{fail(first), abort},
			want:     "context canceled (last error: first)", closes: 1, lines: 1, waits: 1},
		{name: "cancel in the second attempt keeps the first failure without budget",
			attempts: []attempt{fail(first), abort}, budget: time.Millisecond,
			want: "context canceled (last error: first)", closes: 1, lines: 1, waits: 1},
		{name: "cancel in the first attempt gives the cause alone",
			attempts: []attempt{abort}, want: "context canceled"},
		{name: "a failure that comes with the cancellation is the last error",
			attempts: []attempt{func(_ context.Context, cancel context.CancelFunc) error {
				cancel()
				return first
			}},
			want: "context canceled (last error: first)"},
		{name: "cancel while dropping idle connections skips the log and the wait",
			attempts: []attempt{fail(first)}, cancelInClose: true,
			want: "context canceled (last error: first)", closes: 1},
		{name: "cancel after the wait keeps the failure", attempts: []attempt{fail(first)},
			wait: "cancel-late", want: "context canceled (last error: first)",
			closes: 1, lines: 1, waits: 1},
	}
	original := retryWait
	t.Cleanup(func() { retryWait = original })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			waits := 0
			retryWait = func(ctx context.Context, _ time.Duration) error {
				waits++
				if tt.wait != "" {
					cancel()
				}
				if tt.wait == "cancel-late" {
					return nil
				}
				return ctx.Err()
			}
			closer := &cancelCloser{}
			if tt.cancelInClose {
				closer.cancel = cancel
			}
			log := &bytes.Buffer{}
			calls := 0
			opts := fast
			if tt.budget != 0 {
				// One backoff of fast spends it, so the second attempt has none left.
				opts.MaxRetriesTime = tt.budget
			}
			err := Retry(ctx, RetryOptions{BackoffOptions: opts, Stderr: log,
				IdleCloser: closer}, func(ctx context.Context) error {
				calls++
				return tt.attempts[calls-1](ctx, cancel)
			})
			if tt.want == "context canceled" && err != ctx.Err() {
				t.Errorf("Retry() = %v, want the unwrapped context error", err)
			}
			if tt.want != "context canceled" {
				last := first
				if tt.wantAPI {
					last = busy
				}
				if !errors.Is(err, last) {
					t.Errorf("Retry() = %v, want last error %v", err, last)
				}
			}
			var api *GitHubAPIError
			if err == nil || err.Error() != tt.want || !errors.Is(err, context.Canceled) ||
				errors.As(err, &api) != tt.wantAPI {
				t.Errorf("Retry() error = %v, want %q, API error %t", err, tt.want, tt.wantAPI)
			}
			lines := strings.Count(log.String(), "\n")
			if calls != len(tt.attempts) || closer.calls != tt.closes || lines != tt.lines ||
				waits != tt.waits {
				t.Errorf("Retry() calls %d, closes %d, lines %d, waits %d, want %d, %d, %d, %d",
					calls, closer.calls, lines, waits, len(tt.attempts), tt.closes, tt.lines,
					tt.waits)
			}
		})
	}
}

// TestRetryKeepsMarkedFailure checks that a failure marked to be kept on
// cancellation is the result of a cancellation at any point before the next attempt.
func TestRetryKeepsMarkedFailure(t *testing.T) {
	kept := errors.New("kept")
	fast := BackoffOptions{MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
		BackoffStep: time.Millisecond, BackoffCap: time.Millisecond}
	original := retryWait
	t.Cleanup(func() { retryWait = original })
	stages := []string{"attempt", "close", "wait", "after wait", "next attempt"}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			retryWait = func(ctx context.Context, _ time.Duration) error {
				switch stage {
				case "wait":
					cancel()
					return ctx.Err()
				case "after wait":
					cancel()
				}
				return nil
			}
			closer := &cancelCloser{}
			if stage == "close" {
				closer.cancel = cancel
			}
			calls := 0
			err := Retry(ctx, RetryOptions{BackoffOptions: fast, Stderr: &bytes.Buffer{},
				IdleCloser: closer}, func(ctx context.Context) error {
				calls++
				if calls == 2 {
					cancel()
					return fmt.Errorf("aborted: %w", ctx.Err())
				}
				if stage == "attempt" {
					cancel()
				}
				return &retryUnlessCanceled{kept}
			})
			if stage == "next attempt" {
				// The mark ended when the next attempt started.
				if !errors.Is(err, context.Canceled) || !errors.Is(err, kept) ||
					calls != 2 {
					t.Errorf("Retry() = %v after %d calls, want cancellation with %v",
						err, calls, kept)
				}
				return
			}
			if err != kept || calls != 1 {
				t.Errorf("Retry() = %v after %d calls, want %v after 1", err, calls, kept)
			}
		})
	}
}

// cancelOnUnwrap models cancellation while Retry inspects a completed failure.
type cancelOnUnwrap struct {
	error
	cancel context.CancelFunc
}

func (e *cancelOnUnwrap) Unwrap() error {
	e.cancel()
	return e.error
}

func TestRetryCompletedFailure(t *testing.T) {
	original := retryWait
	t.Cleanup(func() { retryWait = original })
	for _, stage := range []string{"inspection", "hook", "pause", "deadline"} {
		check := func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			failure := fmt.Errorf("stalled: %w", context.Canceled)
			closer := &cancelCloser{}
			switch stage {
			case "inspection":
				failure = &cancelOnUnwrap{failure, cancel}
			case "hook":
				closer.cancel = cancel
			case "deadline":
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), time.Second)
				failure = &url.Error{Op: "Get", URL: "https://example.org",
					Err: context.DeadlineExceeded}
			}
			defer cancel()
			waits := 0
			retryWait = func(ctx context.Context, _ time.Duration) error {
				waits++
				if stage == "deadline" {
					if waits == 1 {
						return nil
					}
					<-ctx.Done()
				} else {
					cancel()
				}
				return ctx.Err()
			}
			calls := 0
			log := &bytes.Buffer{}
			opts := RetryOptions{IdleCloser: closer, Stderr: log}
			err := Retry(ctx, opts, func(context.Context) error {
				calls++
				if stage == "deadline" && calls == 1 {
					return errors.New("previous")
				}
				return failure
			})
			if ctx.Err() == nil || !errors.Is(err, ctx.Err()) || !errors.Is(err, failure) {
				t.Errorf("Retry() = %v, want both %v and %v", err, ctx.Err(), failure)
			}
			var request *url.Error
			if stage == "deadline" && (!errors.As(err, &request) || request != failure) {
				t.Errorf("Retry() = %v, lost the request timeout", err)
			}
			if stage == "inspection" && closer.calls != 0 {
				t.Error("closed idle connections after cancellation")
			}
			if (stage == "inspection" || stage == "hook") &&
				(log.Len() != 0 || waits != 0) {
				t.Errorf("unexpected log %q or waits %d", log, waits)
			}
		}
		t.Run(stage, func(t *testing.T) { synctest.Test(t, check) })
	}
}

func Test_waitRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitRetry(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// select picks at random between a due timer and a cancellation.
	for range 100 {
		if err := waitRetry(ctx, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("waitRetry() with a due timer = %v, want %v", err, context.Canceled)
		}
	}
	if err := waitRetry(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
}
