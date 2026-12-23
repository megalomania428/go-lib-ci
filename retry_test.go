package ci

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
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
		waitErr error
		calls   int
		waits   []time.Duration
		log     string
		wantErr error
	}{
		{name: "success", results: []error{nil}, calls: 1},
		{name: "stop", results: []error{&stopRetry{failure}}, calls: 1, wantErr: failure},
		{name: "pause and backoff exceed budget", opts: RetryOptions{
			BackoffOptions: BackoffOptions{MaxRetriesTime: 111 * time.Second,
				BackoffInitial: time.Minute, BackoffCap: time.Minute}},
			results: []error{&retryPause{failure, time.Minute}}, calls: 1, wantErr: failure},
		{name: "pause counted for later backoff", opts: RetryOptions{BackoffOptions: fast},
			results: []error{&retryPause{failure, 5 * time.Millisecond}, failure,
				&retryPause{failure, 5 * time.Millisecond}},
			calls: 3, waits: []time.Duration{6 * time.Millisecond, time.Millisecond},
			log: "==>  failed: failure, sleep 1ms, elapsed 0s of 10ms\n" +
				"==>  failed: failure, sleep 1ms, elapsed 1ms of 10ms\n",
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
			err := Retry(context.Background(), tt.opts, func(context.Context) error {
				calls++
				return tt.results[calls-1]
			})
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

func Test_waitRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitRetry(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := waitRetry(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
}
