// Package ci is documented in doc.go.
// cspell:ignore badurl copyerr defaultdest isdir alives noprogress
// cspell:ignore rawhex stallsig syncfail unparseable
// cspell:ignore geteuid nlink nofollow
package ci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// DownloadOptions controls FetchURL. It carries the transport-agnostic knobs
// shared by every download: retries, low-speed watchdog, progress rendering
// and output sinks. Higher-level helpers such as FetchGitHubRelease build a
// DownloadOptions from their own configuration.
type DownloadOptions struct {
	// Name labels the transfer in progress bars and log lines. When empty it
	// falls back to the destination base name.
	Name string
	// FileMode is applied to the downloaded file. Defaults to 0o755.
	FileMode os.FileMode
	// WantDigest is the expected sha256 of the payload as 64 hex digits in any
	// case. When non-empty the downloaded file is verified and a mismatch causes
	// an error. Any other form is an error before the first request.
	WantDigest string
	// SetHeaders decorates the download request before it is sent. It may be
	// nil. Used to inject authentication or Accept headers. A Range header it
	// sets is removed, since resuming belongs to the download itself.
	//
	// The default client drops Authorization and Proxy-Authorization once a
	// redirect changes origin, as described at NewHTTPClient. A custom HTTPClient
	// with its own CheckRedirect decides that itself.
	SetHeaders func(*http.Request)
	// ConnectTimeout limits the TCP connect, TLS handshake and response. Zero
	// keeps the default of 11 seconds; a negative value is an error.
	ConnectTimeout time.Duration
	// StallTimeout aborts the transfer if less than StallLimit bytes of the
	// response body have been received during that window. Zero keeps the
	// default of 30 seconds. Set to a negative value to disable the watchdog.
	StallTimeout time.Duration
	// StallLimit is the minimum acceptable throughput in bytes per
	// StallTimeout window. Zero keeps the default of 1 byte; a negative value
	// is an error.
	StallLimit int64
	// BackoffOptions carries the retry/backoff schedule knobs shared with
	// RetryOptions and FetchOptions.
	BackoffOptions
	// HTTPClient overrides the default *http.Client. Its own CheckRedirect then
	// decides whether the headers of SetHeaders, credentials included, follow a
	// redirect to another origin.
	HTTPClient *http.Client
	// NoProgressBar disables the curl-like progress bar. By default the
	// progress bar is drawn on Stderr regardless of whether it is a TTY.
	NoProgressBar bool
	// CIMode forces the curl-like non-TTY progress renderer that prints
	// every frame on its own line, suitable for CI logs. When nil the
	// renderer is picked automatically: mpb for TTY, CI renderer
	// otherwise. Explicit true/false overrides the auto-detection.
	CIMode *bool
	// Stdout receives informational messages. Defaults to os.Stdout.
	Stdout io.Writer
	// Stderr receives error and progress output. Defaults to os.Stderr.
	Stderr io.Writer
}

const (
	defaultConnectTimeout      = 11 * time.Second
	defaultStallTimeout        = 30 * time.Second
	defaultStallLimit          = int64(1)
	defaultMaxRetriesTime      = 111 * time.Second
	defaultBackoffInitial      = 1 * time.Second
	defaultBackoffStep         = 1 * time.Second
	defaultBackoffStepAttempts = 3
	defaultBackoffCap          = 7 * time.Second
)

// BackoffOptions carries the retry/backoff schedule knobs shared by
// DownloadOptions, RetryOptions and FetchOptions. It is embedded into each of
// them so the documentation and defaulting live in a single place.
type BackoffOptions struct {
	// MaxRetriesTime is the total wall-clock budget the retry/backoff loop
	// may spend sleeping between attempts before giving up. Zero keeps the
	// default of 111 seconds; a negative value disables retries entirely.
	MaxRetriesTime time.Duration
	// BackoffInitial is the first backoff delay. Zero keeps the default of
	// 1 second.
	BackoffInitial time.Duration
	// BackoffStep is added to the delay after every BackoffStepAttempts
	// attempts. Zero keeps the default of 1 second.
	BackoffStep time.Duration
	// BackoffStepAttempts is the number of attempts in each backoff block:
	// the delay grows by BackoffStep once every BackoffStepAttempts
	// attempts. Zero keeps the default of 3.
	BackoffStepAttempts int
	// BackoffCap caps a single backoff delay; once reached, the schedule
	// resets to BackoffInitial. Zero keeps the default of 7 seconds.
	BackoffCap time.Duration
}

// applyBackoffDefaults fills the zero-value fields of b with their documented
// defaults. It is safe to call more than once.
func applyBackoffDefaults(b *BackoffOptions) {
	if b.MaxRetriesTime == 0 {
		b.MaxRetriesTime = defaultMaxRetriesTime
	}
	if b.BackoffInitial <= 0 {
		b.BackoffInitial = defaultBackoffInitial
	}
	if b.BackoffStep <= 0 {
		b.BackoffStep = defaultBackoffStep
	}
	if b.BackoffStepAttempts <= 0 {
		b.BackoffStepAttempts = defaultBackoffStepAttempts
	}
	if b.BackoffCap <= 0 {
		b.BackoffCap = defaultBackoffCap
	}
}

// Exported retry/backoff defaults so downstream tools can render the same
// values in their help output without duplicating the magic numbers.
const (
	// DefaultMaxRetriesTime is the default retry/backoff wall-clock budget.
	DefaultMaxRetriesTime = defaultMaxRetriesTime
	// DefaultBackoffInitial is the default first backoff delay.
	DefaultBackoffInitial = defaultBackoffInitial
	// DefaultBackoffStep is the default per-block backoff increment.
	DefaultBackoffStep = defaultBackoffStep
	// DefaultBackoffStepAttempts is the default number of attempts per block.
	DefaultBackoffStepAttempts = defaultBackoffStepAttempts
	// DefaultBackoffCap is the default single-attempt backoff cap.
	DefaultBackoffCap = defaultBackoffCap
)

// tempFile is the subset of *os.File used by downloadOnce. Allows tests to
// inject errors for Sync and Close without touching the real syscall.
type tempFile interface {
	io.Writer
	Name() string
	Sync() error
	Close() error
}

// failedWrite records a write error, which a cancellation cannot have caused.
type failedWrite struct {
	io.Writer
	err error
}

func (w *failedWrite) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err != nil {
		w.err = err
	}
	return n, err
}

// osOpenPart opens the private partial-download file: with truncate a new file
// replaces whatever name holds, a link included; otherwise the checked file is
// opened for append. Tests override it to inject Sync or Close errors.
var osOpenPart = func(name string, truncate bool) (tempFile, error) {
	if truncate {
		if err := dropPart(name); err != nil {
			return nil, err
		}
		return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	// A file left by an older version may be readable by others.
	if err := chmodPart(name, 0o600); err != nil {
		return nil, err
	}
	return os.OpenFile(name, os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0)
}

// chmodPart sets the mode of the partial file through a descriptor that refuses a
// symlink, so a link swapped in at its path never lends the mode to its target.
func chmodPart(part string, mode os.FileMode) error {
	f, err := os.OpenFile(part, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	err = f.Chmod(mode)
	_ = f.Close()
	return err
}

// geteuid is the owner a resumable partial file must have. Tests override it to
// stand in for a file of another user without root.
var geteuid = os.Geteuid

// applyDownloadDefaults fills the zero-value fields of opts with their
// documented defaults. It is safe to call more than once.
func applyDownloadDefaults(opts *DownloadOptions) {
	if opts.FileMode == 0 {
		opts.FileMode = 0o755
	}
	if opts.ConnectTimeout == 0 {
		opts.ConnectTimeout = defaultConnectTimeout
	}
	if opts.StallTimeout == 0 {
		opts.StallTimeout = defaultStallTimeout
	}
	if opts.StallLimit == 0 {
		opts.StallLimit = defaultStallLimit
	}
	applyBackoffDefaults(&opts.BackoffOptions)
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = NewHTTPClient(opts.ConnectTimeout)
	}
}

// FetchURL downloads a single file from an http/https URL to dest with the
// same retries, low-speed watchdog, sha256 verification and curl-like
// progress bar used for GitHub release assets. The parent directory of dest
// must already exist. It returns dest on success. An HTTP error status gives an
// error that quotes up to 8192 bytes of the response body.
//
// The partial file .<dest base name>.part next to dest stays private to the
// owner and gets FileMode just before the rename, after the digest check when
// WantDigest is set. One left by an older version may be readable by others
// until an attempt resumes or replaces it. Without WantDigest a partial file of
// an earlier call is discarded: nothing proves it matches the server file.
//
// A 206 reply must start at the partial file size and run to the end of the file.
// A 416 reply naming that size completes the download with the partial file,
// digest check included; any other 416 discards it.
//
// An invalid URL, digest or option fails before any request.
//
// A digest mismatch of a file downloaded from the first byte is not retried unless
// its partial file cannot be removed. After a resume or a 416 reply the download
// is retried while ctx and MaxRetriesTime allow.
//
// Error texts omit the user info, query and fragment of the URL, which may carry
// credentials; the quoted body is the server's own.
//
// A cancellation before the rename returns the context error, wrapped with the
// last failure it did not cause, and keeps the partial file unless a 206 or 416
// reply did not fit.
//
// Under cancellation too, a digest mismatch of a file downloaded from the first
// byte is the error unless its partial file cannot be removed; any other mismatch
// is the last failure wrapped by the context error. The partial file is removed
// when it can be.
func FetchURL(ctx context.Context, url, dest string, opts DownloadOptions) (string,
	error) {
	if url == "" {
		return "", errors.New("url required")
	}
	if dest == "" {
		return "", errors.New("dest required")
	}
	applyDownloadDefaults(&opts)
	if opts.Name == "" {
		opts.Name = filepath.Base(dest)
	}
	if err := downloadWithRetry(ctx, &opts, url, dest); err != nil {
		return "", err
	}
	return dest, nil
}

func downloadWithRetry(
	ctx context.Context, opts *DownloadOptions, url, dest string,
) error {
	if err := checkDownload(opts, url, dest); err != nil {
		return err
	}
	// Compute the deterministic partial-file path once, outside the retry
	// loop, so every attempt works on the same file and a retry can resume
	// from the bytes an earlier attempt already downloaded. Retry only sees
	// the closure, so the path must be fixed here rather than in downloadOnce.
	part := partPath(dest)
	// Without a digest nothing proves that a partial file of an earlier call
	// matches the server file. Retry checks ctx before the first attempt, so a
	// canceled call leaves that file alone.
	stale := opts.WantDigest == ""
	return retry(ctx, opts, "download", func(ctx context.Context) error {
		var err error
		switch {
		case stale:
			err = dropPart(part)
			stale = err != nil
		case partialSize(part) == 0:
			// What cannot be resumed is replaced anyway; a name that cannot be
			// removed fails here, before any request.
			err = dropPart(part)
		}
		if err == nil {
			err = downloadOnce(ctx, opts, url, dest, part)
		}
		return err
	})
}

// checkDownload rejects before any request the input that no retry can fix and
// lowers the case of the digest to match sha256File.
func checkDownload(opts *DownloadOptions, rawURL, dest string) error {
	if rawURL == "" {
		return errors.New("empty download URL")
	}
	// The parse error quotes the URL, which may carry credentials.
	u, err := url.Parse(rawURL)
	if err != nil || !dialableHost(u) {
		return errors.New("invalid download URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported download URL scheme %q", u.Scheme)
	}
	base := filepath.Base(dest)
	// A trailing separator names a directory, whatever Base makes of it.
	if base == "." || base == ".." ||
		strings.HasSuffix(dest, string(filepath.Separator)) {
		return fmt.Errorf("download destination %q names no file", dest)
	}
	if opts.WantDigest != "" {
		digest, ok := sha256Hex(opts.WantDigest)
		if !ok {
			return errors.New("invalid sha256 digest: want 64 hex digits")
		}
		opts.WantDigest = digest
	}
	if opts.ConnectTimeout < 0 {
		return fmt.Errorf("negative ConnectTimeout %s", opts.ConnectTimeout)
	}
	if opts.StallLimit < 0 {
		return fmt.Errorf("negative StallLimit %d", opts.StallLimit)
	}
	return nil
}

// partPath returns the deterministic partial-download file path next to dest.
// It derives from dest alone: two destinations never share it, and Name, a mere
// label, cannot move it to another directory.
//
// The directory part of dest stays as written: after a symlink ".." leads where
// the kernel puts dest, not where a cleaned path points.
func partPath(dest string) string {
	base := filepath.Base(dest)
	return dest[:len(dest)-len(base)] + "." + base + ".part"
}

// dropPart removes the partial file; a missing one is already gone.
func dropPart(part string) error {
	// Unlink, unlike os.Remove, leaves a directory of that name alone.
	if err := syscall.Unlink(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove partial file: %w", err)
	}
	return nil
}

func downloadOnce(
	ctx context.Context, opts *DownloadOptions, url, dest, part string,
) (retErr error) {
	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stalled := &atomic.Bool{}
	// Single progress bar for the whole attempt: created before the HTTP
	// request so wave/indeterminate animation covers connect and TLS, then
	// reconfigured with the real total once the response arrives.
	bar := NewProgressBar(dlCtx, ProgressOptions{
		Name:          opts.Name,
		Total:         -1,
		Stderr:        opts.Stderr,
		CIMode:        opts.CIMode,
		NoProgressBar: opts.NoProgressBar,
	})
	defer func() { bar.Finish(retErr) }()

	// A previous attempt may have left a partial file; ask the server for the
	// remaining bytes via Range so the transfer resumes instead of restarting.
	existing := partialSize(part)
	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, url, nil)
	if err != nil {
		return redactURLError(err)
	}
	if opts.SetHeaders != nil {
		opts.SetHeaders(req)
	}
	// A Range of the caller would publish a slice as the whole file. SetHeaders
	// may write keys in any case straight into the map.
	for key := range req.Header {
		if strings.EqualFold(key, "Range") {
			delete(req.Header, key)
		}
	}
	if existing > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existing))
	}
	resp, err := opts.HTTPClient.Do(req)
	if err != nil {
		return redactURLError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// A failure between the copy and the rename leaves a complete partial
		// file; the server then reports its own size. Anything else is dropped
		// so the next attempt starts clean.
		size, ok := unsatisfiedSize(resp.Header.Get("Content-Range"))
		if !ok || existing == 0 || size != existing {
			if err := dropPart(part); err != nil {
				return err
			}
			return fmt.Errorf("HTTP %s", resp.Status)
		}
		if err := syncPart(part); err != nil {
			return err
		}
		bar.SetTotal(existing)
		bar.AddBytes(existing)
		return publish(ctx, opts, part, dest, true)
	}
	var counter atomic.Int64
	src := &countingReader{r: resp.Body, onRead: func(n int64) {
		counter.Add(n)
	}}
	// The watchdog covers only body reads, an error body included, so slow
	// file operations around them cannot look like a stall.
	if resp.StatusCode != http.StatusOK &&
		resp.StatusCode != http.StatusPartialContent {
		stopWatch := startWatchdog(dlCtx, cancel, stalled, &counter, opts)
		body, _ := errorBody(src)
		stopWatch()
		return fmt.Errorf("HTTP %s: %s", resp.Status, body)
	}
	full := int64(-1)
	if resp.StatusCode == http.StatusPartialContent {
		size, ok := rangeEnd(resp.Header.Get("Content-Range"), existing)
		if !ok {
			if err := dropPart(part); err != nil {
				return err
			}
			return fmt.Errorf("HTTP %s: Content-Range %q does not continue %d bytes",
				resp.Status, resp.Header.Get("Content-Range"), existing)
		}
		full = size
	}
	// Resume only when we asked for a range and the server honored it with
	// 206; a 200 means the server ignored Range and streams the whole file,
	// so the stale prefix must be discarded to avoid a corrupt result.
	resume := existing > 0 && full >= 0
	total := resolveTotal(resp, existing, resume)
	tmp, err := osOpenPart(part, !resume)
	if err != nil {
		return fmt.Errorf("open partial file: %w", err)
	}
	closed := false
	closeTmp := func() error {
		if closed {
			return nil
		}
		closed = true
		return tmp.Close()
	}
	defer func() { _ = closeTmp() }()
	bar.SetTotal(total)
	if resume {
		bar.AddBytes(existing)
	}
	wrapped := bar.WrapReader(src)
	stopWatch := startWatchdog(dlCtx, cancel, stalled, &counter, opts)
	defer stopWatch()
	dst := &failedWrite{Writer: tmp}
	written, copyErr := io.Copy(dst, wrapped)
	_ = wrapped.Close()
	stopWatch()
	if copyErr != nil {
		// Keep the partial file on transfer errors and stalls: preserving it
		// is exactly what lets the next attempt resume from where this left.
		// A failed write stays this attempt's own failure under cancellation.
		if dst.err != nil {
			return dst.err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if stalled.Load() {
			return fmt.Errorf("transfer stalled: %w", copyErr)
		}
		return copyErr
	}
	// A body that matches its own Content-Length can still stop short of the
	// end that Content-Range announced; the kept prefix is resumed later.
	if full >= 0 && existing+written != full {
		return fmt.Errorf("HTTP %s: body ended at %d of %d bytes", resp.Status,
			existing+written, full)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := closeTmp(); err != nil {
		return err
	}
	return publish(ctx, opts, part, dest, resume)
}

// startWatchdog runs watchdog until the returned function stops it and waits for
// it to exit, so no stall line can follow the body. The function may be called
// more than once.
func startWatchdog(
	ctx context.Context, cancel context.CancelFunc, stalled *atomic.Bool,
	counter *atomic.Int64, opts *DownloadOptions,
) func() {
	if opts.StallTimeout <= 0 {
		return func() {}
	}
	watchCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchdog(
			watchCtx, cancel, stalled, counter, opts.StallTimeout, opts.StallLimit,
			opts.Stderr, opts.Name,
		)
	}()
	return func() {
		stop()
		<-done
	}
}

// syncPart flushes a partial file written by an earlier attempt, whose own Sync
// may have failed, before it is published.
func syncPart(part string) error {
	tmp, err := osOpenPart(part, false)
	if err != nil {
		return fmt.Errorf("open partial file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	return tmp.Close()
}

// errDigestMismatch marks a file that fails the expected digest, so that a caller
// adding the cancellation to an error leaves this one as is.
var errDigestMismatch = errors.New("digest mismatch")

// publish verifies the synced partial file and renames it to dest. A mismatch
// after a download from the first byte stops the retries: the expected digest
// itself is wrong.
func publish(
	ctx context.Context, opts *DownloadOptions, part, dest string, resumed bool,
) error {
	if opts.WantDigest != "" {
		// Hash the finished file in a single pass rather than streaming while
		// writing: this stays correct whether the file was resumed or fetched
		// from scratch, since the streamed hasher would miss the prefix.
		got, err := sha256File(part)
		if err != nil {
			return err
		}
		if got != opts.WantDigest {
			mismatch := fmt.Errorf(
				"%w: expected %s, received %s", errDigestMismatch, opts.WantDigest, got,
			)
			// A partial file that is still there would be resumed, so retry.
			if err := dropPart(part); err != nil {
				return fmt.Errorf("%w; %w", mismatch, err)
			}
			// The old part may come from another version of the file, so another
			// attempt starts over.
			if resumed {
				return mismatch
			}
			return &stopRetry{mismatch}
		}
	}
	// One descriptor that refuses a symlink sets the mode and takes it back,
	// even when FileMode denies the owner reading.
	f, err := os.OpenFile(part, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err == nil {
		defer f.Close()
		err = f.Chmod(opts.FileMode)
	}
	if err != nil {
		return err
	}
	// The partial file goes back to private when it stays.
	if err := ctx.Err(); err != nil {
		_ = f.Chmod(0o600)
		return err
	}
	if err := os.Rename(part, dest); err != nil {
		_ = f.Chmod(0o600)
		return err
	}
	return nil
}

// partialSize returns the size of a partial file that is safe to resume: a
// regular file of this user that the owner can read, with no other hard link
// and not a symlink. Anything else gives zero, and the fresh download replaces
// it.
func partialSize(part string) int64 {
	fi, err := os.Lstat(part)
	if err != nil || !fi.Mode().IsRegular() {
		return 0
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	// chmodPart and sha256File open the file for reading.
	if !ok || st.Nlink != 1 || int(st.Uid) != geteuid() ||
		fi.Mode().Perm()&0o400 == 0 {
		return 0
	}
	return fi.Size()
}

// resolveTotal returns the full expected size for progress reporting. For a
// resumed 206 response it prefers the total from Content-Range and otherwise
// adds the already downloaded bytes to the remaining Content-Length.
func resolveTotal(resp *http.Response, existing int64, resume bool) int64 {
	total := resp.ContentLength
	if !resume {
		return total
	}
	if ct := parseContentRangeTotal(resp.Header.Get("Content-Range")); ct > 0 {
		return ct
	}
	if total >= 0 {
		return total + existing
	}
	return total
}

// parseContentRangeTotal extracts the total size from a Content-Range header of
// the form "bytes <start>-<end>/<total>". It returns zero when the total is
// missing or unparseable (e.g. "bytes 0-1/*").
func parseContentRangeTotal(header string) int64 {
	slash := strings.LastIndex(header, "/")
	if slash < 0 {
		return 0
	}
	total, err := strconv.ParseInt(strings.TrimSpace(header[slash+1:]), 10, 64)
	if err != nil {
		return 0
	}
	return total
}

// rangeSpec returns a Content-Range value after its unit, which must be bytes;
// HTTP compares units without regard to case.
func rangeSpec(header string) (string, bool) {
	unit, spec, ok := strings.Cut(header, " ")
	return spec, ok && strings.EqualFold(unit, "bytes")
}

// rangeEnd checks that a 206 Content-Range of the form "bytes <start>-<end>/<size>"
// continues a partial file of offset bytes up to the end of the file, and returns
// the full size.
func rangeEnd(header string, offset int64) (int64, bool) {
	spec, ok := rangeSpec(header)
	span, total, hasTotal := strings.Cut(spec, "/")
	first, last, hasLast := strings.Cut(span, "-")
	start, errStart := strconv.ParseInt(first, 10, 64)
	end, errEnd := strconv.ParseInt(last, 10, 64)
	size, errSize := strconv.ParseInt(total, 10, 64)
	// size > 0 keeps size-1 from overflowing on a hostile header.
	return size, ok && hasTotal && hasLast && errStart == nil && errEnd == nil &&
		errSize == nil && start == offset && end >= start && size > 0 && size-1 == end
}

// unsatisfiedSize returns the full size from a 416 Content-Range of the form
// "bytes */<size>".
func unsatisfiedSize(header string) (int64, bool) {
	spec, ok := rangeSpec(header)
	total, isSize := strings.CutPrefix(spec, "*/")
	size, err := strconv.ParseInt(total, 10, 64)
	return size, ok && isSize && err == nil
}

// redactURLError drops the user info, query and fragment from the URL of a
// request error: they may carry credentials, and the retry log prints the error.
func redactURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL = redactURL(urlErr.URL)
		// net/http quotes a Location header it cannot parse, query and all.
		if strings.HasPrefix(urlErr.Err.Error(), "failed to parse Location header") {
			urlErr.Err = errors.New("failed to parse Location header")
		}
	}
	return err
}

// redactURL drops the parts of a URL that may carry credentials.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(invalid URL)"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

func watchdog(
	ctx context.Context, cancel context.CancelFunc, stalled *atomic.Bool,
	counter *atomic.Int64, window time.Duration, limit int64, stderr io.Writer,
	name string,
) {
	ticker := time.NewTicker(window)
	defer ticker.Stop()
	prev := counter.Load()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cur := counter.Load()
			if cur-prev < limit {
				logLine(stderr, fmt.Sprintf(
					"==> %s: transfer stalled (<%d B in %s), aborting\n",
					name, limit, window,
				))
				stalled.Store(true)
				cancel()
				return
			}
			prev = cur
		}
	}
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// sha256Hex returns sum in lowercase, the form of sha256File, if it is 64 hex
// digits in any case.
func sha256Hex(sum string) (string, bool) {
	digest, err := hex.DecodeString(sum)
	return hex.EncodeToString(digest), err == nil && len(digest) == sha256.Size
}
