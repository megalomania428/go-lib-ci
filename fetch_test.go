// cspell:ignore rawhex stallsig syncfail badurl copyerr defaultdest isdir chmodfail
// cspell:ignore ctxmid cimode nofile closefail alives oneshot ciresume digesterr
// cspell:ignore vbauerster
package ci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vbauerster/mpb/v8"
	"golang.org/x/sys/unix"
)

// closeTmpFdViaProc scans /proc/self/fd for an open descriptor whose target
// contains name and closes it. Used on Linux to inject EBADF into Sync or
// Close on the temp file held by downloadOnce.
func closeTmpFdViaProc(name string) bool {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return false
	}
	closed := false
	for _, e := range entries {
		link, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil {
			continue
		}
		if strings.Contains(link, name) {
			if fd, err := strconv.Atoi(e.Name()); err == nil {
				if unix.Close(fd) == nil {
					closed = true
				}
			}
		}
	}
	return closed
}

// eofClosesReader returns the buffered data without EOF, then on the next
// call closes any open fd whose path contains name and returns EOF.
type eofClosesReader struct {
	data   []byte
	pos    int
	closed bool
	name   string
}

func (r *eofClosesReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		if !r.closed {
			r.closed = true
			closeTmpFdViaProc(r.name)
		}
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

// callDownloadOnce invokes downloadOnce with the deterministic partial-file
// path derived the same way downloadWithRetry derives it, so tests exercise the
// production resume path without recomputing the name at every call site.
func callDownloadOnce(
	ctx context.Context, opts *DownloadOptions, url, dest string,
) error {
	return downloadOnce(ctx, opts, url, dest, partPath(dest))
}

func Test_downloadOnceSyncError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fd shutdown via /proc/self/fd is linux-only")
	}
	name := "syncfail.bin"
	destDir := t.TempDir()
	dest := filepath.Join(destDir, name)
	payload := []byte("payload")

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()

	opts := &DownloadOptions{
		Name:          name,
		NoProgressBar: true,
		StallTimeout:  -1,

		// Wrap the response body so that after the body has been fully read,
		// the temp file's fd is closed via /proc/self/fd, forcing tmp.Sync to
		// return EBADF.
		HTTPClient: fdRewritingClient(srv.Client(), name),

		BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	}

	err := callDownloadOnce(context.Background(), opts, srv.URL, dest)
	if err == nil {
		t.Fatalf("expected Sync error, got nil")
	}
}

func Test_downloadOnceCloseError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fd shutdown via /proc/self/fd is linux-only")
	}
	name := "closefail.bin"
	destDir := t.TempDir()
	dest := filepath.Join(destDir, name)
	payload := []byte("payload")

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()

	// Override osOpenPart so that after Sync succeeds the fd is closed via
	// /proc/self/fd, causing the subsequent tmp.Close() to return EBADF.
	orig := osOpenPart
	t.Cleanup(func() { osOpenPart = orig })
	osOpenPart = func(pth string, truncate bool) (tempFile, error) {
		flag := os.O_WRONLY | os.O_CREATE
		if truncate {
			flag |= os.O_TRUNC
		} else {
			flag |= os.O_APPEND
		}
		f, err := os.OpenFile(pth, flag, 0o644)
		if err != nil {
			return nil, err
		}
		return &closeErrFile{File: f}, nil
	}

	opts := &DownloadOptions{
		Name:          name,
		NoProgressBar: true,
		StallTimeout:  -1,

		HTTPClient: srv.Client(), BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	}

	err := callDownloadOnce(context.Background(), opts, srv.URL, dest)
	if err == nil {
		t.Fatalf("expected Close error, got nil")
	}
}

// closeErrFile wraps *os.File and closes the underlying fd via /proc/self/fd
// after Sync succeeds, so that the subsequent Close returns EBADF.
type closeErrFile struct {
	*os.File
}

func (f *closeErrFile) Sync() error {
	if err := f.File.Sync(); err != nil {
		return err
	}
	closeTmpFdViaProc(f.Name())
	return nil
}

// fdRewritingClient returns an http.Client whose response bodies are wrapped
// in eofClosesReader so that the temp file fd is closed once the body has
// been fully read.
func fdRewritingClient(base *http.Client, name string) *http.Client {
	c := *base
	c.Transport = &fdClosingTransport{base: base.Transport, name: name}
	return &c
}

type fdClosingTransport struct {
	base http.RoundTripper
	name string
}

func (t *fdClosingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	orig := resp.Body
	resp.Body = &wrappedBody{r: &eofClosesReader{data: readAllClose(orig),
		name: t.name}}
	return resp, nil
}

type wrappedBody struct {
	r io.Reader
}

func (b *wrappedBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *wrappedBody) Close() error               { return nil }

func readAllClose(r io.ReadCloser) []byte {
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		panic(fmt.Sprintf("readAllClose: %v", err))
	}
	return data
}

// tmpUnlinkingClient returns an http.Client whose response bodies, once fully
// read, trigger removal of any temp files matching ".<name>.*" inside
// dirToClean. The temp file's fd stays open so Sync/Close succeed, but the
// subsequent os.Chmod on tmpPath fails with ENOENT.
func tmpUnlinkingClient(base *http.Client, name, dirToClean string) *http.Client {
	c := *base
	c.Transport = &tmpUnlinkTransport{
		base: base.Transport, name: name, dir: dirToClean,
	}
	return &c
}

type tmpUnlinkTransport struct {
	base http.RoundTripper
	name string
	dir  string
}

func (t *tmpUnlinkTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	orig := resp.Body
	resp.Body = &wrappedBody{r: &eofUnlinksReader{
		data: readAllClose(orig), dir: t.dir, name: t.name,
	}}
	return resp, nil
}

type eofUnlinksReader struct {
	data     []byte
	pos      int
	dir      string
	name     string
	unlinked bool
}

func (r *eofUnlinksReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		if !r.unlinked {
			r.unlinked = true
			removeTempFiles(r.dir, r.name)
		}
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func removeTempFiles(dir, name string) {
	prefix := "." + name + "."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// Test_downloadOnceChmodError covers the os.Chmod failure branch in
// downloadOnce: after the temp file has been synced and closed, its directory
// entry is removed so Chmod(tmpPath) returns ENOENT.
func Test_downloadOnceChmodError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("temp-file removal trick is linux-specific")
	}
	name := "chmodfail.bin"
	destDir := t.TempDir()
	dest := filepath.Join(destDir, name)
	payload := []byte("payload")

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()

	opts := &DownloadOptions{
		Name:           name,
		NoProgressBar:  true,
		StallTimeout:   -1,
		HTTPClient:     tmpUnlinkingClient(srv.Client(), name, destDir),
		BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	}
	err := callDownloadOnce(context.Background(), opts, srv.URL, dest)
	if err == nil {
		t.Fatalf("expected chmod error, got nil")
	}
}

func Test_downloadWithRetry(t *testing.T) {
	payload := []byte("data")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()
	destDir := t.TempDir()

	type args struct {
		ctx  context.Context
		opts *DownloadOptions
		url  string
		dest string
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		errSub  string
	}{
		{
			name: "downloads and verifies digest",
			args: args{
				ctx: context.Background(),
				opts: &DownloadOptions{
					Name:          "ok.bin",
					HTTPClient:    srv.Client(),
					NoProgressBar: true,
					StallTimeout:  -1,

					WantDigest: digest, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
				},
				url:  srv.URL,
				dest: filepath.Join(destDir, "ok.bin"),
			},
			wantErr: false,
		},
		{
			name: "empty url errors",
			args: args{
				ctx: context.Background(),
				opts: &DownloadOptions{
					Name:          "bad.bin",
					NoProgressBar: true,
					StallTimeout:  -1,

					Stderr: io.Discard, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
				},
				url:  "",
				dest: filepath.Join(destDir, "bad.bin"),
			},
			wantErr: true,
			errSub:  "empty download URL",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := downloadWithRetry(
				tt.args.ctx, tt.args.opts, tt.args.url, tt.args.dest,
			)
			if (err != nil) != tt.wantErr {
				t.Errorf("downloadWithRetry() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errSub != "" && !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("downloadWithRetry() error = %v, want substring %q", err, tt.errSub)
			}
		})
	}
}

func Test_downloadOnce(t *testing.T) {
	payload := []byte("payload body")
	sum := sha256.Sum256(payload)
	goodDigest := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()

	nonOkSrv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "nope", http.StatusForbidden)
		}),
	)
	defer nonOkSrv.Close()

	destDir := t.TempDir()
	// midCtx is canceled by cancelingTransport inside the attempt, after the
	// progress bar was created on it; the transport answers only once that
	// mpb bar has stopped, so WrapReader always meets a stopped bar.
	midCtx, cancelMid := context.WithCancel(context.Background())
	defer cancelMid()
	var midBar *mpb.Bar
	addBar := mpbAddBar
	mpbAddBar = func(
		p *mpb.Progress, total int64, filler mpb.BarFiller,
		options ...mpb.BarOption,
	) (*mpb.Bar, error) {
		bar, err := addBar(p, total, filler, options...)
		midBar = bar
		return bar, err
	}
	defer func() { mpbAddBar = addBar }()

	type args struct {
		ctx  context.Context
		opts *DownloadOptions
		url  string
		dest string
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		errSub  string
	}{
		{
			name: "successful download writes file",
			args: args{
				ctx: context.Background(),
				opts: &DownloadOptions{
					Name:          "ok.bin",
					HTTPClient:    srv.Client(),
					NoProgressBar: true,
					StallTimeout:  -1,
					WantDigest:    goodDigest,
				},
				url:  srv.URL,
				dest: filepath.Join(destDir, "ok.bin"),
			},
			wantErr: false,
		},
		{
			name: "non-200 status errors",
			args: args{
				ctx: context.Background(),
				opts: &DownloadOptions{
					Name:          "forbidden.bin",
					HTTPClient:    nonOkSrv.Client(),
					NoProgressBar: true,
					StallTimeout:  -1,
				},
				url:  nonOkSrv.URL,
				dest: filepath.Join(destDir, "forbidden.bin"),
			},
			wantErr: true,
			errSub:  "403 Forbidden",
		},
		{
			name: "digest mismatch errors",
			args: args{
				ctx: context.Background(),
				opts: &DownloadOptions{
					Name:          "mis.bin",
					HTTPClient:    srv.Client(),
					NoProgressBar: true,
					StallTimeout:  -1,
					WantDigest:    strings.Repeat("a", 64),
				},
				url:  srv.URL,
				dest: filepath.Join(destDir, "mis.bin"),
			},
			wantErr: true,
			errSub:  "digest mismatch",
		},
		{
			name: "open partial failure errors",
			args: args{
				ctx: context.Background(),
				opts: &DownloadOptions{
					Name:          "blocker_under_file",
					HTTPClient:    srv.Client(),
					NoProgressBar: true,
					StallTimeout:  -1,
				},
				url:  srv.URL,
				dest: filepath.Join(destDir, "blocker_under_file", "child"),
			},
			wantErr: true,
			errSub:  "open partial file",
		},
		{
			name: "canceled during the attempt in mpb mode returns the context error",
			args: args{
				ctx: midCtx,
				opts: &DownloadOptions{
					Name: "ctxmid-mpb.bin",
					HTTPClient: &http.Client{Transport: &cancelingTransport{
						cancel: cancelMid, stopped: func() { midBar.Wait() },
					}},
					Stderr:       io.Discard,
					CIMode:       ptrBool(false),
					StallTimeout: -1,
				},
				url:  "http://example/asset", // DevSkim: ignore DS137138
				dest: filepath.Join(destDir, "ctxmid-mpb.bin"),
			},
			wantErr: true,
			errSub:  "context canceled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.args.opts != nil && tt.args.opts.Name == "blocker_under_file" {
				blocker := filepath.Join(destDir, "blocker_under_file")
				if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
					t.Fatalf("seed blocker: %v", err)
				}
			}
			err := callDownloadOnce(
				tt.args.ctx, tt.args.opts, tt.args.url, tt.args.dest,
			)
			if (err != nil) != tt.wantErr {
				t.Errorf("downloadOnce() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errSub != "" && !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("downloadOnce() error = %v, want substring %q", err, tt.errSub)
			}
		})
	}
}

func Test_downloadOnceRequestError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("x"))
		}),
	)
	srv.Close() // closed server -> connection refused on download
	destDir := t.TempDir()
	opts := &DownloadOptions{
		Name:          "closed.bin",
		HTTPClient:    srv.Client(),
		NoProgressBar: true,
		StallTimeout:  -1,
		Stderr:        io.Discard,
	}
	err := callDownloadOnce(
		context.Background(), opts, srv.URL,
		filepath.Join(destDir, "closed.bin"),
	)
	if err == nil {
		t.Fatalf("expected transport error from closed server")
	}
}

func Test_downloadOnceBadURL(t *testing.T) {
	destDir := t.TempDir()
	opts := &DownloadOptions{
		Name:          "badurl.bin",
		NoProgressBar: true,
		StallTimeout:  -1,
	}
	err := callDownloadOnce(
		context.Background(), opts, "ht!tp://invalid url with spaces",
		filepath.Join(destDir, "badurl.bin"),
	)
	if err == nil {
		t.Fatalf("expected new request error")
	}
	if strings.Contains(err.Error(), "spaces") {
		t.Errorf("error = %v, want the URL left out", err)
	}
}

func Test_downloadOnceCopyError(t *testing.T) {
	destDir := t.TempDir()
	opts := &DownloadOptions{
		Name:          "copyerr.bin",
		NoProgressBar: true,
		StallTimeout:  -1,
		Stderr:        io.Discard,
		HTTPClient: &http.Client{
			Transport: &failingBodyTransport{},
		},
	}
	err := callDownloadOnce(
		context.Background(), opts,
		"http://example/asset", // DevSkim: ignore DS137138
		filepath.Join(destDir, "copyerr.bin"),
	)
	if err == nil {
		t.Fatalf("expected copy error from failing body transport")
	}
}

type failingBodyTransport struct{}

func (t *failingBodyTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(&errReader{err: errors.New("copy failed")}),
	}, nil
}

// cancelingTransport cancels the caller's context, waits until the progress
// bar of the download has stopped and only then serves a failing body, so the
// download meets the cancellation after its bar was created and stopped.
type cancelingTransport struct {
	cancel  context.CancelFunc
	stopped func()
}

func (t *cancelingTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	t.cancel()
	t.stopped()
	return &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(&errReader{err: errors.New("copy failed")}),
	}, nil
}

func Test_downloadOnceRenameFailure(t *testing.T) {
	payload := []byte("rename me")
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()
	destDir := t.TempDir()
	// dest exists as a directory -> os.Rename returns EISDIR.
	dest := filepath.Join(destDir, "isdir.bin")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatalf("mkdir dest: %v", err)
	}
	opts := &DownloadOptions{
		Name:          "isdir.bin",
		HTTPClient:    srv.Client(),
		NoProgressBar: true,
		StallTimeout:  -1,
	}
	err := callDownloadOnce(context.Background(), opts, srv.URL, dest)
	if err == nil {
		t.Fatalf("expected rename error, got nil")
	}
	if !strings.Contains(err.Error(), "rename") {
		// On some platforms rename over an existing dir may return a
		// different errno; the important check is that an error surfaced.
		t.Logf(`rename error does not contain "rename": %v`, err)
	}
	info, err := os.Stat(partPath(dest))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("partial file after a failed rename: %v, %v, want mode 0600", info, err)
	}
}

// Test_downloadOnceParentCtxCanceledDuringCopy exercises the `ctx.Err() != nil`
// branch inside downloadOnce: copy aborts because the parent ctx (and thus
// dlCtx) is canceled mid-transfer.
func Test_downloadOnceParentCtxCanceledDuringCopy(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				_, _ = w.Write([]byte{'x'})
				f.Flush()
			}
			<-release
		}),
	)
	defer srv.Close()
	defer close(release)
	destDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	opts := &DownloadOptions{
		Name:          "ctxmid.bin",
		HTTPClient:    srv.Client(),
		NoProgressBar: true,
		StallTimeout:  -1,
		Stderr:        io.Discard,
	}
	err := callDownloadOnce(
		ctx, opts, srv.URL, filepath.Join(destDir, "ctxmid.bin"),
	)
	if err == nil {
		t.Fatalf("expected ctx-canceled error, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

func Test_downloadOnceTransferStalledShortCircuit(t *testing.T) {
	name := "stallsig.bin"
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				_, _ = w.Write([]byte{'x'})
				f.Flush()
			}
			<-release
		}),
	)
	defer srv.Close()
	defer close(release)
	destDir := t.TempDir()
	opts := &DownloadOptions{
		Name:          name,
		HTTPClient:    srv.Client(),
		NoProgressBar: true,
		StallTimeout:  100 * time.Millisecond,
		StallLimit:    1024 * 1024,
		Stderr:        io.Discard,
	}
	err := callDownloadOnce(
		context.Background(), opts, srv.URL,
		filepath.Join(destDir, name),
	)
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("expected stalled error, got %v", err)
	}
}

func TestFetchURL(t *testing.T) {
	payload := []byte("fetch url payload")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()

	t.Run("downloads plain http url", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "plain.bin")
		got, err := FetchURL(context.Background(), srv.URL, dest, DownloadOptions{
			NoProgressBar: true,
			StallTimeout:  -1,

			HTTPClient: srv.Client(),
			WantDigest: digest, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
		})
		if err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		if got != dest {
			t.Errorf("FetchURL returned %s, want %s", got, dest)
		}
		body, err := os.ReadFile(dest)
		if err != nil {
			t.Fatalf("read dest: %v", err)
		}
		if !bytes.Equal(body, payload) {
			t.Errorf("payload mismatch: %q", body)
		}
		info, err := os.Stat(dest)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Errorf("unexpected mode: %v", info.Mode())
		}
	})

	t.Run("default client and name fallback", func(t *testing.T) {
		// No HTTPClient and no Name: exercises applyDownloadDefaults building
		// a real client and FetchURL deriving Name from the dest base name.
		dest := filepath.Join(t.TempDir(), "derived.bin")
		got, err := FetchURL(context.Background(), srv.URL, dest, DownloadOptions{
			NoProgressBar: true,
			StallTimeout:  -1, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
		})
		if err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		if got != dest {
			t.Errorf("FetchURL returned %s, want %s", got, dest)
		}
	})

	t.Run("zero StallTimeout and MaxRetriesTime use defaults", func(t *testing.T) {
		// StallTimeout and MaxRetriesTime left at zero: exercises the
		// applyDownloadDefaults branches that fall back to
		// defaultStallTimeout and defaultMaxRetriesTime.
		dest := filepath.Join(t.TempDir(), "defaults.bin")
		got, err := FetchURL(context.Background(), srv.URL, dest, DownloadOptions{
			NoProgressBar: true,
			HTTPClient:    srv.Client(),
		})
		if err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		if got != dest {
			t.Errorf("FetchURL returned %s, want %s", got, dest)
		}
	})

	t.Run("download failure surfaces error", func(t *testing.T) {
		failSrv := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "boom", http.StatusInternalServerError)
			}),
		)
		defer failSrv.Close()
		dest := filepath.Join(t.TempDir(), "fail.bin")
		_, err := FetchURL(context.Background(), failSrv.URL, dest, DownloadOptions{
			NoProgressBar: true,
			StallTimeout:  -1,

			HTTPClient: failSrv.Client(),
			Stderr:     io.Discard, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
		})
		if err == nil || !strings.Contains(err.Error(), "500 Internal Server Error") {
			t.Fatalf("expected download failure error, got %v", err)
		}
	})

	t.Run("custom headers are applied", func(t *testing.T) {
		var gotHeader string
		hdrSrv := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Get("X-Test")
				_, _ = w.Write(payload)
			}),
		)
		defer hdrSrv.Close()
		dest := filepath.Join(t.TempDir(), "hdr.bin")
		_, err := FetchURL(context.Background(), hdrSrv.URL, dest, DownloadOptions{
			NoProgressBar: true,
			StallTimeout:  -1,

			HTTPClient: hdrSrv.Client(),
			SetHeaders: func(req *http.Request) {
				req.Header.Set("X-Test", "yes")
			}, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
		})
		if err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		if gotHeader != "yes" {
			t.Errorf("SetHeaders not applied, got %q", gotHeader)
		}
	})

	t.Run("canceled context in mpb mode returns the context error", func(t *testing.T) {
		// Retry stops before the first attempt, so no bar is created at all.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dest := filepath.Join(t.TempDir(), "canceled.bin")
		_, err := FetchURL(ctx, srv.URL, dest, DownloadOptions{
			Stderr:         io.Discard,
			CIMode:         ptrBool(false),
			StallTimeout:   -1,
			HTTPClient:     srv.Client(),
			BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("FetchURL error = %v, want context.Canceled", err)
		}
	})

	t.Run("empty url rejected", func(t *testing.T) {
		_, err := FetchURL(context.Background(), "", "/tmp/x", DownloadOptions{})
		if err == nil || !strings.Contains(err.Error(), "url required") {
			t.Fatalf("expected url required error, got %v", err)
		}
	})

	t.Run("empty dest rejected", func(t *testing.T) {
		_, err := FetchURL(context.Background(), srv.URL, "", DownloadOptions{})
		if err == nil || !strings.Contains(err.Error(), "dest required") {
			t.Fatalf("expected dest required error, got %v", err)
		}
	})
}

type stubTransport struct{}

func (stubTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, nil }

type errReader struct{ err error }

func (r *errReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return 0, r.err
}

func Test_watchdog(t *testing.T) {
	type args struct {
		ctx     context.Context
		stalled *atomic.Bool
		counter *atomic.Int64
		window  time.Duration
		limit   int64
		name    string
	}
	tests := []struct {
		name        string
		args        args
		wantStalled bool
		wantStderr  string
	}{
		{
			name: "context already canceled returns silently",
			args: args{
				ctx: func() context.Context {
					c, cancel := context.WithCancel(context.Background())
					cancel()
					return c
				}(),
				stalled: &atomic.Bool{},
				counter: &atomic.Int64{},
				window:  time.Second,
				limit:   1,
				name:    "x.bin",
			},
			wantStalled: false,
			wantStderr:  "",
		},
		{
			name: "stall detected aborts transfer",
			args: args{
				ctx:     context.Background(),
				stalled: &atomic.Bool{},
				counter: &atomic.Int64{},
				window:  20 * time.Millisecond,
				limit:   1024,
				name:    "y.bin",
			},
			wantStalled: true,
			wantStderr:  "transfer stalled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(tt.args.ctx)
			defer cancel()
			stderr := &bytes.Buffer{}
			watchdog(
				ctx, cancel, tt.args.stalled, tt.args.counter,
				tt.args.window, tt.args.limit, stderr, tt.args.name,
			)
			if tt.args.stalled.Load() != tt.wantStalled {
				t.Errorf("stalled = %v, want %v", tt.args.stalled.Load(), tt.wantStalled)
			}
			if tt.wantStderr != "" && !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("watchdog stderr = %q, want substring %q", stderr.String(),
					tt.wantStderr)
			}
		})
	}
}

// Test_watchdogProgressUpdates exercises the branch in which throughput stays
// above StallLimit so the watchdog keeps moving prev forward and exits only
// once the context is canceled.
func Test_watchdogProgressUpdates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stalled := &atomic.Bool{}
	var counter atomic.Int64
	stderr := &bytes.Buffer{}

	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				counter.Add(1024 * 1024) // 1 MiB >> StallLimit (1024 B) to keep watchdog happy
			}
		}
	}()

	time.AfterFunc(80*time.Millisecond, cancel)
	watchdog(
		ctx, cancel, stalled, &counter,
		15*time.Millisecond, 1024, stderr, "z.bin",
	)
	<-done
	if stalled.Load() {
		t.Errorf("watchdog must not flag stall while throughput is high")
	}
}

func TestRetry(t *testing.T) {
	type args struct {
		ctxFn func() context.Context
		opts  RetryOptions
		fn    func(*int) func(context.Context) error
	}
	tests := []struct {
		name       string
		args       args
		wantErr    bool
		errSub     string
		wantCalls  int
		wantLogSub string
	}{
		{
			name: "succeeds on first attempt applies nil Stderr default",
			args: args{
				ctxFn: context.Background,
				opts:  RetryOptions{Name: "ok"},
				fn: func(calls *int) func(context.Context) error {
					return func(context.Context) error {
						*calls++
						return nil
					}
				},
			},
			wantErr:   false,
			wantCalls: 1,
		},
		{
			name: "succeeds after transient failures logs new format",
			args: args{
				ctxFn: context.Background,
				opts: RetryOptions{
					Name: "retry-ok", BackoffOptions: BackoffOptions{MaxRetriesTime: time.Second,
						BackoffInitial: time.Millisecond, BackoffStep: time.Millisecond,
						BackoffCap: time.Millisecond},
				},
				fn: func(calls *int) func(context.Context) error {
					return func(context.Context) error {
						*calls++
						if *calls < 3 {
							return errors.New("transient")
						}
						return nil
					}
				},
			},
			wantErr:    false,
			wantCalls:  3,
			wantLogSub: "==> retry-ok failed: transient, sleep 1ms, elapsed 1ms of 1s",
		},
		{
			name: "budget bounds the number of attempts",
			args: args{
				ctxFn: context.Background,
				// A 3ms budget with a flat 1ms backoff allows three sleeps
				// (waited 1ms, 2ms, 3ms) before the fourth would exceed it,
				// so the function is invoked four times in total.
				opts: RetryOptions{
					Name: "defaults", BackoffOptions: BackoffOptions{
						MaxRetriesTime: 3 * time.Millisecond, BackoffInitial: time.Millisecond,
						BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
					},
				},
				fn: func(calls *int) func(context.Context) error {
					return func(context.Context) error {
						*calls++
						return errors.New("hard fail")
					}
				},
			},
			wantErr:   true,
			errSub:    "hard fail",
			wantCalls: 4,
		},
		{
			name: "negative MaxRetriesTime disables retries",
			args: args{
				ctxFn: context.Background,
				opts: RetryOptions{
					Name: "SleepMax", BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
				},
				fn: func(calls *int) func(context.Context) error {
					return func(context.Context) error {
						*calls++
						return errors.New("boom")
					}
				},
			},
			wantErr:   true,
			errSub:    "boom",
			wantCalls: 1,
		},
		{
			name: "already canceled context aborts before first call",
			args: args{
				ctxFn: func() context.Context {
					c, cancel := context.WithCancel(context.Background())
					cancel()
					return c
				},
				opts: RetryOptions{
					Name: "canceled", BackoffOptions: BackoffOptions{MaxRetriesTime: time.Second,
						BackoffInitial: time.Millisecond, BackoffStep: time.Millisecond,
						BackoffCap: time.Millisecond},
				},
				fn: func(calls *int) func(context.Context) error {
					return func(context.Context) error {
						*calls++
						return errors.New("must not run")
					}
				},
			},
			wantErr:   true,
			errSub:    context.Canceled.Error(),
			wantCalls: 0,
		},
		{
			name: "context canceled during backoff sleep surfaces",
			args: args{
				ctxFn: func() context.Context {
					c, cancel := context.WithCancel(context.Background())
					time.AfterFunc(20*time.Millisecond, cancel)
					return c
				},
				opts: RetryOptions{
					Name: "cancel-during-sleep", BackoffOptions: BackoffOptions{
						MaxRetriesTime: time.Minute, BackoffInitial: time.Minute,
						BackoffStep: time.Minute, BackoffCap: time.Minute,
					},
				},
				fn: func(calls *int) func(context.Context) error {
					return func(context.Context) error {
						*calls++
						return errors.New("again")
					}
				},
			},
			wantErr: true,
			errSub:  context.Canceled.Error(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log bytes.Buffer
			opts := tt.args.opts
			if opts.Stderr == nil && tt.wantLogSub != "" {
				opts.Stderr = &log
			}
			calls := 0
			err := Retry(tt.args.ctxFn(), opts, tt.args.fn(&calls))
			if (err != nil) != tt.wantErr {
				t.Errorf("Retry() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errSub != "" && !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("Retry() error = %v, want substring %q", err, tt.errSub)
			}
			if tt.wantCalls > 0 && calls != tt.wantCalls {
				t.Errorf("Retry() calls = %d, want %d", calls, tt.wantCalls)
			}
			if tt.wantLogSub != "" && !strings.Contains(log.String(), tt.wantLogSub) {
				t.Errorf("Retry() log = %q, want substring %q", log.String(),
					tt.wantLogSub)
			}
		})
	}
}

func Test_sha256File(t *testing.T) {
	dir := t.TempDir()
	existingPath := filepath.Join(dir, "data")
	payload := []byte("hash me")
	if err := os.WriteFile(existingPath, payload, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])
	missingPath := filepath.Join(dir, "missing")

	type args struct {
		path string
	}
	tests := []struct {
		name    string
		args    args
		want    string
		wantErr bool
	}{
		{
			name:    "computes digest of file contents",
			args:    args{path: existingPath},
			want:    want,
			wantErr: false,
		},
		{
			name:    "missing file errors",
			args:    args{path: missingPath},
			want:    "",
			wantErr: true,
		},
		{
			name:    "unreadable source surfaces io error",
			args:    args{path: "/proc/self/mem"},
			want:    "",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sha256File(tt.args.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("sha256File() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("sha256File() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_downloadOnce_ciProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "out.bin")
	trueVal := true
	opts := &DownloadOptions{
		Name:       "out.bin",
		FileMode:   0o644,
		HTTPClient: srv.Client(),
		CIMode:     &trueVal,
		Stderr:     io.Discard,
		Stdout:     io.Discard,
	}
	if err := callDownloadOnce(context.Background(), opts, srv.URL, dest); err != nil {
		t.Fatalf("downloadOnce CI path: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("payload mismatch")
	}
}

func Test_downloadOnce_ciProgress_unknownTotal(t *testing.T) {
	payload := bytes.Repeat([]byte("y"), 512)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// No Content-Length – triggers unknown-total wave path in ciRenderer.
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "out.bin")
	trueVal := true
	opts := &DownloadOptions{
		Name:       "out.bin",
		FileMode:   0o644,
		HTTPClient: srv.Client(),
		CIMode:     &trueVal,
		Stderr:     io.Discard,
		Stdout:     io.Discard,
	}
	if err := callDownloadOnce(context.Background(), opts, srv.URL, dest); err != nil {
		t.Fatalf("downloadOnce CI unknown-total: %v", err)
	}
}

// TestRetryClosesIdleConnectionsRedials verifies that a request which hangs
// past ResponseHeaderTimeout does not pin subsequent retries to the same dead
// HTTP/2 connection: each attempt must open a fresh TCP connection.
func TestRetryClosesIdleConnectionsRedials(t *testing.T) {
	var newConns atomic.Int64
	var reqs atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			if reqs.Add(1) <= 2 {
				time.Sleep(400 * time.Millisecond)
			}
			_, _ = w.Write([]byte("ok"))
		}),
	)
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	client := srv.Client()
	tr := client.Transport.(*http.Transport)
	tr.ResponseHeaderTimeout = 100 * time.Millisecond
	tr.DisableKeepAlives = true

	var attempts int
	err := Retry(context.Background(), RetryOptions{
		Name:   "redial",
		Stderr: io.Discard,
		BackoffOptions: BackoffOptions{
			MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
			BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
		},
		IdleCloser: tr,
	}, func(ctx context.Context) error {
		attempts++
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	})
	if err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if int64(attempts) != newConns.Load() {
		t.Errorf("new connections = %d, want %d (one per attempt)",
			newConns.Load(), attempts)
	}
}

// rangeResumeHandler serves full a payload and honors Range requests. The
// first GET (no Range) writes only the first half and then aborts the
// connection; later Range requests return 206 with the requested remainder.
func rangeResumeHandler(
	t *testing.T, payload []byte, ranges *[]string,
) http.HandlerFunc {
	t.Helper()
	half := len(payload) / 2
	return func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		*ranges = append(*ranges, rng)
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				_, _ = w.Write(payload[:half])
				f.Flush()
			}
			panic(http.ErrAbortHandler)
		}
		var start int64
		_, _ = fmt.Sscanf(rng, "bytes=%d-", &start)
		rest := payload[start:]
		w.Header().Set("Content-Range", fmt.Sprintf(
			"bytes %d-%d/%d", start, len(payload)-1, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(rest)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(rest)
	}
}

func Test_downloadResumesFromPartial(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefgh"), 512)
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	var ranges []string
	srv := httptest.NewServer(rangeResumeHandler(t, payload, &ranges))
	defer srv.Close()

	destDir := t.TempDir()
	dest := filepath.Join(destDir, "resume.bin")
	opts := &DownloadOptions{
		Name:          "resume.bin",
		FileMode:      0o644,
		HTTPClient:    srv.Client(),
		NoProgressBar: true,
		StallTimeout:  -1,
		WantDigest:    digest,
		Stderr:        io.Discard,
		BackoffOptions: BackoffOptions{
			MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
			BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
		},
	}
	if err := downloadWithRetry(context.Background(), opts, srv.URL, dest); err != nil {
		t.Fatalf("downloadWithRetry: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(payload))
	}
	if len(ranges) < 2 {
		t.Fatalf("expected at least 2 requests, got %d", len(ranges))
	}
	want := fmt.Sprintf("bytes=%d-", len(payload)/2)
	if ranges[1] != want {
		t.Errorf("second request Range = %q, want %q", ranges[1], want)
	}
	if _, err := os.Stat(partPath(dest)); !os.IsNotExist(err) {
		t.Errorf("partial file must be gone after success, stat err = %v", err)
	}
}

// Test_downloadResetsPartialOn200 covers a server that ignores Range and
// replies 200 with the whole body: a pre-seeded stale partial file must be
// truncated so the result is not a corrupt concatenation.
func Test_downloadResetsPartialOn200(t *testing.T) {
	payload := []byte("the full and correct body")
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()

	destDir := t.TempDir()
	dest := filepath.Join(destDir, "reset.bin")
	opts := &DownloadOptions{
		Name:           "reset.bin",
		FileMode:       0o644,
		HTTPClient:     srv.Client(),
		NoProgressBar:  true,
		StallTimeout:   -1,
		Stderr:         io.Discard,
		BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	}
	// Seed a stale partial file that the ignored Range request would otherwise
	// prepend to the full body.
	part := partPath(dest)
	if err := os.WriteFile(part, []byte("STALE-PREFIX"), 0o644); err != nil {
		t.Fatalf("seed partial: %v", err)
	}
	if err := callDownloadOnce(context.Background(), opts, srv.URL, dest); err != nil {
		t.Fatalf("downloadOnce: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("payload = %q, want %q", got, payload)
	}
}

// Test_downloadNoResumeSingleAttempt confirms the non-resume path is unchanged:
// a file that downloads in one attempt with no pre-existing partial ends up
// byte-identical and leaves no partial behind.
func Test_downloadNoResumeSingleAttempt(t *testing.T) {
	payload := []byte("one shot payload")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()

	destDir := t.TempDir()
	dest := filepath.Join(destDir, "oneshot.bin")
	opts := &DownloadOptions{
		Name:           "oneshot.bin",
		FileMode:       0o644,
		HTTPClient:     srv.Client(),
		NoProgressBar:  true,
		StallTimeout:   -1,
		WantDigest:     digest,
		Stderr:         io.Discard,
		BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	}
	if err := callDownloadOnce(context.Background(), opts, srv.URL, dest); err != nil {
		t.Fatalf("downloadOnce: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("payload mismatch")
	}
	if _, err := os.Stat(partPath(dest)); !os.IsNotExist(err) {
		t.Errorf("no partial file expected, stat err = %v", err)
	}
}

// Test_downloadDropsPartialOn416 covers a stale partial that is already at
// least as long as the target: the server answers 416 and downloadOnce must
// drop the partial so a later attempt can restart clean.
func Test_downloadDropsPartialOn416(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				http.Error(w, "range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			_, _ = w.Write([]byte("body"))
		}),
	)
	defer srv.Close()

	destDir := t.TempDir()
	dest := filepath.Join(destDir, "big.bin")
	opts := &DownloadOptions{
		Name:           "big.bin",
		FileMode:       0o644,
		HTTPClient:     srv.Client(),
		NoProgressBar:  true,
		StallTimeout:   -1,
		Stderr:         io.Discard,
		BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	}
	part := partPath(dest)
	if err := os.WriteFile(part, []byte("already-long-enough"), 0o644); err != nil {
		t.Fatalf("seed partial: %v", err)
	}
	err := callDownloadOnce(context.Background(), opts, srv.URL, dest)
	if err == nil || !strings.Contains(err.Error(), "416") {
		t.Fatalf("expected 416 error, got %v", err)
	}
	if _, statErr := os.Stat(part); !os.IsNotExist(statErr) {
		t.Errorf("partial file must be dropped on 416, stat err = %v", statErr)
	}
}

func Test_partPath(t *testing.T) {
	tests := []struct {
		name string
		dest string
		want string
	}{
		{
			name: "hidden file named after dest",
			dest: "/tmp/dir/asset.bin",
			want: filepath.Join("/tmp/dir", ".asset.bin.part"),
		},
		{
			name: "relative dest",
			dest: "tool",
			want: ".tool.part",
		},
		{
			name: "directory kept as written",
			dest: "/a/link/../x",
			want: "/a/link/../.x.part",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := partPath(tt.dest); got != tt.want {
				t.Errorf("partPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

func Test_resolveTotal(t *testing.T) {
	resp := func(length int64, contentRange string) *http.Response {
		h := http.Header{}
		if contentRange != "" {
			h.Set("Content-Range", contentRange)
		}
		return &http.Response{ContentLength: length, Header: h}
	}
	tests := []struct {
		name     string
		resp     *http.Response
		existing int64
		resume   bool
		want     int64
	}{
		{"no resume returns content length", resp(50, ""), 0, false, 50},
		{"resume prefers content-range total", resp(30, "bytes 20-49/50"), 20,
			true, 50},
		{"resume adds existing when no range", resp(30, ""), 20, true, 50},
		{"resume unknown length returns as-is", resp(-1, ""), 20, true, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveTotal(tt.resp, tt.existing, tt.resume)
			if got != tt.want {
				t.Errorf("resolveTotal() = %d, want %d", got, tt.want)
			}
		})
	}
}

func Test_parseContentRangeTotal(t *testing.T) {
	tests := []struct {
		header string
		want   int64
	}{
		{"bytes 0-9/100", 100},
		{"bytes 0-9/*", 0},
		{"malformed-without-slash", 0},
		{"", 0},
	}
	for _, tt := range tests {
		t.Run(tt.header, func(t *testing.T) {
			if got := parseContentRangeTotal(tt.header); got != tt.want {
				t.Errorf("parseContentRangeTotal(%q) = %d, want %d",
					tt.header, got, tt.want)
			}
		})
	}
}

// Test_downloadResumeSeedsCIRenderer resumes a download with the CI progress
// renderer enabled so the branch that pre-seeds the renderer with the already
// downloaded byte count is exercised.
func Test_downloadResumeSeedsCIRenderer(t *testing.T) {
	payload := bytes.Repeat([]byte("z"), 1024)
	var ranges []string
	srv := httptest.NewServer(rangeResumeHandler(t, payload, &ranges))
	defer srv.Close()

	destDir := t.TempDir()
	dest := filepath.Join(destDir, "ciresume.bin")
	trueVal := true
	opts := &DownloadOptions{
		Name:         "ciresume.bin",
		FileMode:     0o644,
		HTTPClient:   srv.Client(),
		CIMode:       &trueVal,
		Stderr:       io.Discard,
		Stdout:       io.Discard,
		StallTimeout: -1,
		BackoffOptions: BackoffOptions{
			MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
			BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
		},
	}
	if err := downloadWithRetry(context.Background(), opts, srv.URL, dest); err != nil {
		t.Fatalf("downloadWithRetry: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Errorf("payload mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

// Test_downloadOnceDigestFileError covers the branch where sha256File fails
// after a successful transfer: the finished partial file is unlinked at EOF
// (its fd stays open so Sync/Close succeed) so the by-path hash read returns
// ENOENT.
func Test_downloadOnceDigestFileError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("temp-file removal trick is linux-specific")
	}
	name := "digesterr.bin"
	destDir := t.TempDir()
	dest := filepath.Join(destDir, name)
	payload := []byte("payload")

	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			_, _ = w.Write(payload)
		}),
	)
	defer srv.Close()

	opts := &DownloadOptions{
		Name:           name,
		FileMode:       0o644,
		NoProgressBar:  true,
		StallTimeout:   -1,
		WantDigest:     strings.Repeat("a", 64),
		HTTPClient:     tmpUnlinkingClient(srv.Client(), name, destDir),
		BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	}
	err := callDownloadOnce(context.Background(), opts, srv.URL, dest)
	if err == nil {
		t.Fatalf("expected sha256File error, got nil")
	}
}

// fetchRecorder keeps the Range header of every request a test server receives.
type fetchRecorder struct {
	mu     sync.Mutex
	ranges []string
}

func (r *fetchRecorder) record(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ranges = append(r.ranges, req.Header.Get("Range"))
}

func (r *fetchRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ranges...)
}

// fetchServer records each request and then answers it with handler.
func fetchServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server,
	*fetchRecorder) {
	t.Helper()
	rec := &fetchRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			rec.record(r)
			handler(w, r)
		}),
	)
	t.Cleanup(srv.Close)
	return srv, rec
}

// servePayload answers like a file server, honoring Range with 206 and 416.
func servePayload(payload []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(payload))
	}
}

// fetchDigest returns the sha256 of payload as lowercase hex.
func fetchDigest(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// fetchBackoff allows several attempts a millisecond apart.
var fetchBackoff = BackoffOptions{
	MaxRetriesTime: time.Second, BackoffInitial: time.Millisecond,
	BackoffStep: time.Millisecond, BackoffCap: time.Millisecond,
}

// fetchOptions returns quiet options for srv that make a single attempt.
func fetchOptions(srv *httptest.Server) DownloadOptions {
	return DownloadOptions{
		FileMode: 0o644, NoProgressBar: true, StallTimeout: -1,
		HTTPClient: srv.Client(), Stderr: io.Discard,
		BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	}
}

// seedPart writes data to the partial file of dest with the given mode.
func seedPart(t *testing.T, dest string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(partPath(dest), data, mode); err != nil {
		t.Fatalf("seed partial: %v", err)
	}
}

// assertFile fails unless path holds want.
func assertFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("%s = %q, %v; want %q", filepath.Base(path), got, err, want)
	}
}

// assertAbsent fails unless path is missing.
func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s must be absent, lstat err = %v", filepath.Base(path), err)
	}
}

// eofHookClient returns a client for srv that runs hook once a response body
// reaches EOF, before the download sees the EOF.
func eofHookClient(srv *httptest.Server, hook func()) *http.Client {
	c := *srv.Client()
	c.Transport = &eofHookTransport{base: c.Transport, hook: hook}
	return &c
}

type eofHookTransport struct {
	base http.RoundTripper
	hook func()
}

func (t *eofHookTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &eofHookBody{ReadCloser: resp.Body, hook: t.hook}
	return resp, nil
}

type eofHookBody struct {
	io.ReadCloser
	hook func()
	done bool
}

func (b *eofHookBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) && !b.done {
		b.done = true
		b.hook()
	}
	return n, err
}

// syncErrFile fails every Sync.
type syncErrFile struct{ *os.File }

func (f *syncErrFile) Sync() error { return errors.New("sync failed") }

// slowSyncFile delays Sync past several watchdog windows.
type slowSyncFile struct {
	*os.File
	spy *stallSpy
}

func (f *slowSyncFile) Sync() error {
	f.spy.slow()
	return f.File.Sync()
}

// failSyncFile fails Sync as a full disk would.
type failSyncFile struct{ *os.File }

func (f *failSyncFile) Sync() error { return errors.New("sync failed") }

// slowOpenPart delays every osOpenPart call past several watchdog windows until
// the test ends.
func slowOpenPart(t *testing.T, spy *stallSpy) {
	t.Helper()
	orig := osOpenPart
	t.Cleanup(func() { osOpenPart = orig })
	osOpenPart = func(name string, truncate bool) (tempFile, error) {
		spy.slow()
		return orig(name, truncate)
	}
}

// stallSpy is a Stderr that records a stall line written while a slow file
// operation runs. A stall line at another time costs only a retry: a scheduler
// pause before the first body read is not what the tests check.
type stallSpy struct{ busy, hit atomic.Bool }

func (s *stallSpy) Write(p []byte) (int, error) {
	if s.busy.Load() && bytes.Contains(p, []byte("transfer stalled")) {
		s.hit.Store(true)
	}
	return len(p), nil
}

// slow blocks past several watchdog windows of 200 ms.
func (s *stallSpy) slow() {
	s.busy.Store(true)
	time.Sleep(500 * time.Millisecond)
	s.busy.Store(false)
}

// wrapOpenPart makes osOpenPart return the file wrapped by wrap until the test
// ends.
func wrapOpenPart(t *testing.T, wrap func(*os.File) tempFile) {
	t.Helper()
	orig := osOpenPart
	t.Cleanup(func() { osOpenPart = orig })
	osOpenPart = func(name string, truncate bool) (tempFile, error) {
		f, err := orig(name, truncate)
		if err != nil {
			return nil, err
		}
		return wrap(f.(*os.File)), nil
	}
}

// TestFetchURLPartialName checks that Name only labels the transfer: with a slash
// it used to move the partial file into a missing directory.
func TestFetchURLPartialName(t *testing.T) {
	payload := []byte("named payload")
	srv, _ := fetchServer(t, servePayload(payload))
	dest := filepath.Join(t.TempDir(), "asset.bin")
	opts := fetchOptions(srv)
	opts.Name = "sub/label"
	if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
		t.Fatalf("FetchURL: %v", err)
	}
	assertFile(t, dest, payload)
}

// TestFetchURLFileModes checks that the partial file is private while it holds
// data and that FileMode reaches only the published file.
func TestFetchURLFileModes(t *testing.T) {
	payload := []byte("private payload")
	srv, _ := fetchServer(t, servePayload(payload))
	dest := filepath.Join(t.TempDir(), "mode.bin")
	var partMode os.FileMode
	opts := fetchOptions(srv)
	opts.FileMode = 0o640
	opts.HTTPClient = eofHookClient(srv, func() {
		if info, err := os.Stat(partPath(dest)); err == nil {
			partMode = info.Mode().Perm()
		}
	})
	if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
		t.Fatalf("FetchURL: %v", err)
	}
	if partMode != 0o600 {
		t.Errorf("partial file mode = %v, want 0600", partMode)
	}
	if info, err := os.Stat(dest); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("dest: %v, %v, want mode 0640", info, err)
	}
}

// Test_downloadOnceContentRange checks 206 replies against the partial file: only
// a range that continues it to the end of the file is written.
func Test_downloadOnceContentRange(t *testing.T) {
	partial := func(contentRange, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", contentRange)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte(body))
		}
	}
	tests := []struct {
		name, seed, contentRange, body string
		errSub, wantPart, wantDest     string
	}{
		{name: "another offset drops the partial file", seed: "abc",
			contentRange: "bytes 0-9/10", body: "0123456789", errSub: "Content-Range"},
		{name: "a slice without Range is not published", contentRange: "bytes 0-4/10",
			body: "01234", errSub: "Content-Range"},
		{name: "a short body keeps the partial file", seed: "012",
			contentRange: "bytes 3-9/10", body: "345", errSub: "body ended at 6 of 10",
			wantPart: "012345"},
		{name: "a whole file without Range is published", contentRange: "bytes 0-9/10",
			body: "0123456789", wantDest: "0123456789"},
		{name: "the unit is matched without case", seed: "012",
			contentRange: "BYTES 3-9/10", body: "3456789", wantDest: "0123456789"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := fetchServer(t, partial(tt.contentRange, tt.body))
			dest := filepath.Join(t.TempDir(), "range.bin")
			if tt.seed != "" {
				seedPart(t, dest, []byte(tt.seed), 0o600)
			}
			opts := fetchOptions(srv)
			err := callDownloadOnce(context.Background(), &opts, srv.URL, dest)
			if (tt.errSub == "") != (err == nil) ||
				(err != nil && !strings.Contains(err.Error(), tt.errSub)) {
				t.Fatalf("downloadOnce() error = %v, want %q", err, tt.errSub)
			}
			check := func(path, want string) {
				if want == "" {
					assertAbsent(t, path)
				} else {
					assertFile(t, path, []byte(want))
				}
			}
			check(partPath(dest), tt.wantPart)
			check(dest, tt.wantDest)
		})
	}
}

// TestFetchURLCompletePartialOn416 checks that a complete partial file left by an
// earlier run is published when the server answers its Range with 416.
func TestFetchURLCompletePartialOn416(t *testing.T) {
	payload := []byte("complete payload")
	srv, rec := fetchServer(t, servePayload(payload))
	dest := filepath.Join(t.TempDir(), "done.bin")
	seedPart(t, dest, payload, 0o600)
	opts := fetchOptions(srv)
	opts.WantDigest = fetchDigest(payload)
	if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
		t.Fatalf("FetchURL: %v", err)
	}
	assertFile(t, dest, payload)
	assertAbsent(t, partPath(dest))
	want := []string{fmt.Sprintf("bytes=%d-", len(payload))}
	if got := rec.seen(); !slices.Equal(got, want) {
		t.Errorf("Range headers = %q, want %q", got, want)
	}
}

// Test_downloadOnceSyncsCompletePartial checks that a complete partial file is
// reopened and synced before a 416 publishes it.
func Test_downloadOnceSyncsCompletePartial(t *testing.T) {
	payload := []byte("complete payload")
	t.Run("a failed sync keeps the partial file", func(t *testing.T) {
		srv, _ := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "sync.bin")
		seedPart(t, dest, payload, 0o600)
		wrapOpenPart(t, func(f *os.File) tempFile { return &syncErrFile{File: f} })
		opts := fetchOptions(srv)
		err := callDownloadOnce(context.Background(), &opts, srv.URL, dest)
		if err == nil || !strings.Contains(err.Error(), "sync failed") {
			t.Fatalf("downloadOnce() error = %v, want the sync error", err)
		}
		assertFile(t, partPath(dest), payload)
		assertAbsent(t, dest)
	})
	t.Run("a vanished partial file fails the attempt", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "gone.bin")
		seedPart(t, dest, payload, 0o600)
		srv, _ := fetchServer(t, func(w http.ResponseWriter, _ *http.Request) {
			_ = os.Remove(partPath(dest))
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(payload)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		})
		opts := fetchOptions(srv)
		err := callDownloadOnce(context.Background(), &opts, srv.URL, dest)
		if err == nil || !strings.Contains(err.Error(), "open partial file") {
			t.Fatalf("downloadOnce() error = %v, want the open error", err)
		}
		assertAbsent(t, dest)
	})
}

// TestFetchURLStalePartial checks which partial files left by an earlier call are
// resumed: only with a digest that proves the result.
func TestFetchURLStalePartial(t *testing.T) {
	payload := []byte("fresh payload from the server")
	t.Run("without a digest it is discarded", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "stale.bin")
		seedPart(t, dest, []byte("STALE"), 0o600)
		_, err := FetchURL(context.Background(), srv.URL, dest, fetchOptions(srv))
		if err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
		if got := rec.seen(); !slices.Equal(got, []string{""}) {
			t.Errorf("Range headers = %q, want one request without Range", got)
		}
	})
	t.Run("with a digest it is resumed", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "resume.bin")
		seedPart(t, dest, payload[:5], 0o600)
		opts := fetchOptions(srv)
		opts.WantDigest = fetchDigest(payload)
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
		if got := rec.seen(); !slices.Equal(got, []string{"bytes=5-"}) {
			t.Errorf("Range headers = %q, want one resumed request", got)
		}
	})
	t.Run("a canceled call keeps it", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "canceled.bin")
		seedPart(t, dest, []byte("STALE"), 0o600)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := FetchURL(ctx, srv.URL, dest, fetchOptions(srv))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("FetchURL error = %v, want context.Canceled", err)
		}
		assertFile(t, partPath(dest), []byte("STALE"))
		if got := rec.seen(); len(got) != 0 {
			t.Errorf("requests = %d, want none", len(got))
		}
	})
	t.Run("one that cannot be removed fails the attempt", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "kept.bin")
		// A non-empty directory cannot be removed, even by root.
		keep := filepath.Join(partPath(dest), "keep")
		if err := os.MkdirAll(keep, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		_, err := FetchURL(context.Background(), srv.URL, dest, fetchOptions(srv))
		if err == nil || !strings.Contains(err.Error(), "remove partial file") {
			t.Fatalf("FetchURL error = %v, want the removal error", err)
		}
		if got := rec.seen(); len(got) != 0 {
			t.Errorf("requests = %d, want none", len(got))
		}
	})
	t.Run("a directory in its place is kept", func(t *testing.T) {
		for _, digest := range []string{"", fetchDigest(payload)} {
			for _, sub := range []string{"", "keep"} {
				srv, rec := fetchServer(t, servePayload(payload))
				dest := filepath.Join(t.TempDir(), "dir.bin")
				if err := os.MkdirAll(filepath.Join(partPath(dest), sub),
					0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				opts := fetchOptions(srv)
				opts.WantDigest = digest
				_, err := FetchURL(context.Background(), srv.URL, dest, opts)
				if err == nil || !strings.Contains(err.Error(), "remove partial file") {
					t.Fatalf("digest %q, sub %q: FetchURL error = %v, want the removal"+
						" error", digest, sub, err)
				}
				if got := rec.seen(); len(got) != 0 {
					t.Errorf("digest %q, sub %q: requests = %d, want none", digest, sub,
						len(got))
				}
				info, err := os.Stat(partPath(dest))
				if err != nil || !info.IsDir() {
					t.Errorf("digest %q, sub %q: directory: %v, %v, want it kept", digest,
						sub, info, err)
				}
			}
		}
	})
	t.Run("a destination through a symlink keeps another partial file", func(t *testing.T) {
		srv, _ := fetchServer(t, servePayload(payload))
		root := t.TempDir()
		deep := filepath.Join(root, "deep", "real")
		if err := os.MkdirAll(deep, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		link := filepath.Join(root, "link")
		if err := os.Symlink(deep, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		// The kernel puts dest in root/deep; a cleaned path would name root/x.
		sep := string(filepath.Separator)
		dest := link + sep + ".." + sep + "x"
		other := partPath(filepath.Join(root, "x"))
		if err := os.WriteFile(other, []byte("KEEP"), 0o600); err != nil {
			t.Fatalf("write other: %v", err)
		}
		if _, err := FetchURL(context.Background(), srv.URL, dest,
			fetchOptions(srv)); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, filepath.Join(root, "deep", "x"), payload)
		assertFile(t, other, []byte("KEEP"))
	})
	t.Run("a cancellation beats a failed removal", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "late.bin")
		keep := filepath.Join(partPath(dest), "keep")
		if err := os.MkdirAll(keep, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		ctx := &lateCancelCtx{Context: context.Background()}
		_, err := FetchURL(ctx, srv.URL, dest, fetchOptions(srv))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("FetchURL error = %v, want context.Canceled", err)
		}
		if got := rec.seen(); len(got) != 0 {
			t.Errorf("requests = %d, want none", len(got))
		}
	})
}

// lateCancelCtx reports cancellation from the second Err call on: Retry checks
// ctx once before the first attempt, so the attempt itself sees the cancellation.
type lateCancelCtx struct {
	context.Context
	calls atomic.Int32
}

func (c *lateCancelCtx) Err() error {
	if c.calls.Add(1) > 1 {
		return context.Canceled
	}
	return nil
}

// TestFetchURLDigest checks the digest form and which mismatches are retried.
func TestFetchURLDigest(t *testing.T) {
	payload := []byte("digest payload of some length")
	t.Run("upper case matches", func(t *testing.T) {
		srv, _ := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "upper.bin")
		opts := fetchOptions(srv)
		opts.WantDigest = strings.ToUpper(fetchDigest(payload))
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
	})
	t.Run("a fresh download is not retried", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "fresh.bin")
		var stderr bytes.Buffer
		opts := fetchOptions(srv)
		opts.WantDigest = strings.Repeat("0", 64)
		opts.BackoffOptions = fetchBackoff
		opts.Stderr = &stderr
		_, err := FetchURL(context.Background(), srv.URL, dest, opts)
		if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
			t.Fatalf("FetchURL error = %v, want a digest mismatch", err)
		}
		if got := rec.seen(); len(got) != 1 {
			t.Errorf("requests = %d, want 1", len(got))
		}
		if strings.Contains(stderr.String(), "failed:") {
			t.Errorf("retry output %q, want none", stderr.String())
		}
		assertAbsent(t, partPath(dest))
		assertAbsent(t, dest)
	})
	t.Run("a resumed download starts over", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "over.bin")
		seedPart(t, dest, []byte("WRONG"), 0o600)
		opts := fetchOptions(srv)
		opts.WantDigest = fetchDigest(payload)
		opts.BackoffOptions = fetchBackoff
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
		if got := rec.seen(); !slices.Equal(got, []string{"bytes=5-", ""}) {
			t.Errorf("Range headers = %q, want a resume and then a fresh request", got)
		}
	})
}

// TestFetchURLInvalidInput checks that input no retry can fix fails before any
// request and leaves the partial file alone.
func TestFetchURLInvalidInput(t *testing.T) {
	srv, rec := fetchServer(t, servePayload([]byte("payload")))
	dir := t.TempDir()
	dest := filepath.Join(dir, "in.bin")
	seedPart(t, dest, []byte("KEEP"), 0o600)
	tests := []struct {
		name, url, dest, errSub string
		edit                    func(*DownloadOptions)
	}{
		{name: "unsupported scheme", url: "ftp://example/x", dest: dest,
			errSub: "unsupported download URL scheme"},
		{name: "no host", url: "http:///x", dest: dest, errSub: "invalid download URL"},
		{name: "port without host", url: "http://:80/x", dest: dest,
			errSub: "invalid download URL"},
		{name: "port out of range", url: "http://localhost:65536/x", dest: dest,
			errSub: "invalid download URL"},
		{name: "unparsable", url: "http://bad host/x", dest: dest,
			errSub: "invalid download URL"},
		{name: "destination without a file name", url: srv.URL,
			dest: dir + string(filepath.Separator) + "..", errSub: "names no file"},
		{name: "destination with a trailing separator", url: srv.URL,
			dest: dest + string(filepath.Separator), errSub: "names no file"},
		{name: "short digest", url: srv.URL, dest: dest, errSub: "invalid sha256 digest",
			edit: func(o *DownloadOptions) { o.WantDigest = strings.Repeat("a", 63) }},
		{name: "non-hex digest", url: srv.URL, dest: dest,
			errSub: "invalid sha256 digest",
			edit:   func(o *DownloadOptions) { o.WantDigest = strings.Repeat("g", 64) }},
		{name: "negative ConnectTimeout", url: srv.URL, dest: dest,
			errSub: "negative ConnectTimeout",
			edit:   func(o *DownloadOptions) { o.ConnectTimeout = -time.Second }},
		{name: "negative StallLimit", url: srv.URL, dest: dest,
			errSub: "negative StallLimit",
			edit:   func(o *DownloadOptions) { o.StallLimit = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			opts := fetchOptions(srv)
			opts.BackoffOptions = fetchBackoff
			opts.Stderr = &stderr
			if tt.edit != nil {
				tt.edit(&opts)
			}
			_, err := FetchURL(context.Background(), tt.url, tt.dest, opts)
			if err == nil || !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("FetchURL error = %v, want %q", err, tt.errSub)
			}
			if stderr.Len() != 0 {
				t.Errorf("retry output %q, want none", stderr.String())
			}
		})
	}
	if got := rec.seen(); len(got) != 0 {
		t.Errorf("requests = %d, want none", len(got))
	}
	assertFile(t, partPath(dest), []byte("KEEP"))
}

// TestFetchURLStalledErrorBody checks that the watchdog also covers the body of
// an error status, which used to hang the attempt.
func TestFetchURLStalledErrorBody(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("partial"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-release
		}),
	)
	defer srv.Close()
	defer close(release)
	opts := fetchOptions(srv)
	opts.StallTimeout = 200 * time.Millisecond
	opts.StallLimit = 1024
	dest := filepath.Join(t.TempDir(), "stall.bin")
	done := make(chan error, 1)
	go func() {
		_, err := FetchURL(context.Background(), srv.URL, dest, opts)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "HTTP 500 Internal Server") {
			t.Fatalf("FetchURL error = %v, want the status", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the error body read hung")
	}
}

// TestFetchURLWatchdogCoversOnlyBody checks that slow file operations before and
// after the body no longer look like a stalled transfer.
func TestFetchURLWatchdogCoversOnlyBody(t *testing.T) {
	tests := []struct {
		name string
		slow func(t *testing.T, spy *stallSpy)
	}{
		{name: "slow Sync", slow: func(t *testing.T, spy *stallSpy) {
			wrapOpenPart(t, func(f *os.File) tempFile {
				return &slowSyncFile{File: f, spy: spy}
			})
		}},
		{name: "slow open", slow: slowOpenPart},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := []byte("quick payload")
			srv, _ := fetchServer(t, servePayload(payload))
			spy := &stallSpy{}
			tt.slow(t, spy)
			opts := fetchOptions(srv)
			opts.StallTimeout = 200 * time.Millisecond
			opts.StallLimit = 1
			opts.Stderr = spy
			// A stall before the first body read is retried, not failed.
			opts.BackoffOptions = fetchBackoff
			dest := filepath.Join(t.TempDir(), "slow.bin")
			if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
				t.Fatalf("FetchURL: %v", err)
			}
			if spy.hit.Load() {
				t.Error("a slow file operation looked like a stalled transfer")
			}
			assertFile(t, dest, payload)
		})
	}
}

// TestFetchURLCancelAfterResumedMismatch checks that a cancellation during the
// attempt after a resumed digest mismatch returns the context error with the
// mismatch attached, not the bare mismatch of a file that is gone.
func TestFetchURLCancelAfterResumedMismatch(t *testing.T) {
	payload := make([]byte, 1<<16)
	for i := range payload {
		payload[i] = byte(i)
	}
	started := make(chan struct{})
	var hits atomic.Int32
	srv, rec := fetchServer(t, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 5-%d/%d",
				len(payload)-1, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[5:])
			return
		}
		// The attempt from scratch is healthy until the call is canceled.
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload[:10])
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	})
	dest := filepath.Join(t.TempDir(), "resumed.bin")
	seedPart(t, dest, []byte("WRONG"), 0o600)
	opts := fetchOptions(srv)
	opts.WantDigest = fetchDigest(payload)
	opts.BackoffOptions = fetchBackoff
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-started
		cancel()
	}()
	_, err := FetchURL(ctx, srv.URL, dest, opts)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, errDigestMismatch) {
		t.Fatalf("FetchURL error = %v, want context.Canceled with the mismatch", err)
	}
	if got := rec.seen(); !slices.Equal(got, []string{"bytes=5-", ""}) {
		t.Errorf("Range headers = %q, want a resume and a fresh request", got)
	}
	assertAbsent(t, dest)
}

// TestFetchURLWriteFailureUnderCancellation checks that a write error that comes
// with a cancellation stays in the error next to the context error.
func TestFetchURLWriteFailureUnderCancellation(t *testing.T) {
	srv, rec := fetchServer(t, servePayload([]byte("unwritten payload")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wrapOpenPart(t, func(f *os.File) tempFile {
		return &cancelWriteFile{File: f, cancel: cancel}
	})
	opts := fetchOptions(srv)
	opts.BackoffOptions = fetchBackoff
	_, err := FetchURL(ctx, srv.URL, filepath.Join(t.TempDir(), "full.bin"), opts)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("FetchURL error = %v, want context.Canceled with ENOSPC", err)
	}
	if got := rec.seen(); len(got) != 1 {
		t.Errorf("requests = %d, want 1", len(got))
	}
}

// cancelWriteFile cancels the call and then fails the write as a full disk does.
type cancelWriteFile struct {
	*os.File
	cancel context.CancelFunc
}

func (f *cancelWriteFile) Write([]byte) (int, error) {
	f.cancel()
	return 0, unix.ENOSPC
}

// TestFetchURLCancelBeforeRename checks that a cancellation after the body is
// returned instead of publishing the file, that a mismatch of a fresh download stays
// the error while one after a resume or a 416 reply comes with the cancellation,
// and that only a mismatching partial file is dropped.
func TestFetchURLCancelBeforeRename(t *testing.T) {
	payload := []byte("canceled payload")
	tests := []struct {
		name, digest                      string
		keepPart, failSync, resume, whole bool
	}{
		{name: "without digest", keepPart: true},
		{name: "mismatching digest", digest: strings.Repeat("0", 64)},
		{name: "mismatching digest after a resume", digest: strings.Repeat("0", 64),
			resume: true},
		{name: "mismatching digest after a 416", digest: strings.Repeat("0", 64),
			whole: true},
		{name: "failing Sync", keepPart: true, failSync: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, rec := fetchServer(t, servePayload(payload))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			opts := fetchOptions(srv)
			opts.WantDigest = tt.digest
			if tt.failSync {
				// With retries off, Retry still wraps the context around the failure.
				wrapOpenPart(t, func(f *os.File) tempFile {
					return &failSyncFile{File: f}
				})
			} else {
				opts.BackoffOptions = fetchBackoff
			}
			opts.HTTPClient = eofHookClient(srv, cancel)
			dest := filepath.Join(t.TempDir(), "cancel.bin")
			if tt.resume {
				// A digest lets the call resume the partial file of an earlier one.
				seedPart(t, dest, payload[:4], 0o600)
			}
			if tt.whole {
				// A partial file as long as the payload gets a 416 whose body is never read,
				// so the cancellation comes with the reply.
				seedPart(t, dest, bytes.Repeat([]byte("x"), len(payload)), 0o600)
				base := srv.Client().Transport
				opts.HTTPClient = &http.Client{Transport: testRoundTrip(
					func(r *http.Request) (*http.Response, error) {
						resp, err := base.RoundTrip(r)
						cancel()
						return resp, err
					})}
			}
			if tt.resume || tt.whole {
				// A file already in place must neither come back nor change.
				if err := os.WriteFile(dest, []byte("old"), 0o644); err != nil {
					t.Fatalf("seed dest: %v", err)
				}
			}
			path, err := FetchURL(ctx, srv.URL, dest, opts)
			switch {
			case tt.resume || tt.whole:
				// A mismatch that another attempt would retry is the last failure.
				want := "context canceled (last error: digest mismatch: "
				got := fmt.Sprint(err)
				if path != "" || !errors.Is(err, context.Canceled) ||
					!errors.Is(err, errDigestMismatch) || !strings.HasPrefix(got, want) {
					t.Fatalf("FetchURL = %q, %v; want \"\" and %q", path, err, want)
				}
			case tt.digest != "":
				// A fresh mismatch is a permanent failure, which beats the cancellation.
				if err == nil || errors.Is(err, context.Canceled) ||
					!strings.Contains(err.Error(), "digest mismatch") {
					t.Fatalf("FetchURL error = %v, want the digest mismatch", err)
				}
			default:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("FetchURL error = %v, want context.Canceled", err)
				}
			}
			if got := rec.seen(); len(got) != 1 {
				t.Errorf("requests = %d, want 1", len(got))
			}
			if tt.resume || tt.whole {
				assertFile(t, dest, []byte("old"))
			} else {
				assertAbsent(t, dest)
			}
			if !tt.keepPart {
				assertAbsent(t, partPath(dest))
				return
			}
			assertFile(t, partPath(dest), payload)
			info, err := os.Stat(partPath(dest))
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("partial file: %v, %v, want mode 0600", info, err)
			}
		})
	}
}

// TestFetchURLErrorsHideCredentials checks that error texts leave out the user
// info, query and fragment of the URL and the credential headers.
func TestFetchURLErrorsHideCredentials(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}),
	)
	defer failing.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	// net/http quotes a Location header it cannot parse.
	badRedirect := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location",
				"http://loc-user:loc-pass@127.0.0.1/bad%/x?sig=location-secret")
			w.WriteHeader(http.StatusFound)
		}),
	)
	defer badRedirect.Close()
	for _, srv := range []*httptest.Server{failing, closed, badRedirect} {
		u := strings.Replace(srv.URL, "http://", "http://user-secret:pass-secret@", 1) +
			"/file?token=query-secret#frag-secret"
		opts := fetchOptions(srv)
		opts.SetHeaders = func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer auth-secret")
			req.Header.Set("Proxy-Authorization", "Basic proxy-secret")
		}
		_, err := FetchURL(context.Background(), u,
			filepath.Join(t.TempDir(), "secret.bin"), opts)
		if err == nil {
			t.Fatalf("FetchURL(%s) succeeded", srv.URL)
		}
		for _, secret := range []string{"user-secret", "pass-secret", "query-secret",
			"frag-secret", "auth-secret", "proxy-secret", "location-secret",
			"loc-user", "loc-pass"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %q reveals %s", err, secret)
			}
		}
	}
}

// TestFetchURLRedirectDropsCredentials checks that the default client does not
// pass the credential headers on to another origin.
func TestFetchURLRedirectDropsCredentials(t *testing.T) {
	payload := []byte("redirected payload")
	var mu sync.Mutex
	var got []string
	target := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got = append(got, r.Header.Get("Authorization"),
				r.Header.Get("Proxy-Authorization"))
			mu.Unlock()
			_, _ = w.Write(payload)
		}),
	)
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/file", http.StatusFound)
		}),
	)
	defer origin.Close()
	dest := filepath.Join(t.TempDir(), "redirect.bin")
	_, err := FetchURL(context.Background(), origin.URL, dest, DownloadOptions{
		NoProgressBar: true, StallTimeout: -1, Stderr: io.Discard,
		BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
		SetHeaders: func(req *http.Request) {
			req.Header.Set("Authorization", "Bearer auth-secret")
			req.Header.Set("Proxy-Authorization", "Basic proxy-secret")
		},
	})
	if err != nil {
		t.Fatalf("FetchURL: %v", err)
	}
	assertFile(t, dest, payload)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, []string{"", ""}) {
		t.Errorf("target saw credentials %q, want none", got)
	}
}

// TestFetchURLDropsCallerRange checks that a Range set by SetHeaders, with a key
// in any case, never reaches the server, so the whole file is published.
func TestFetchURLDropsCallerRange(t *testing.T) {
	payload := []byte("0123456789")
	srv, rec := fetchServer(t, servePayload(payload))
	opts := fetchOptions(srv)
	opts.SetHeaders = func(req *http.Request) {
		req.Header.Set("Range", "bytes=0-3")
		req.Header["range"] = []string{"bytes=4-5"}
	}
	dest := filepath.Join(t.TempDir(), "whole.bin")
	if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
		t.Fatalf("FetchURL: %v", err)
	}
	assertFile(t, dest, payload)
	if got := rec.seen(); !slices.Equal(got, []string{""}) {
		t.Errorf("Range headers = %q, want one request without Range", got)
	}
}

// TestFetchURLPartialLinks checks that a link or a file of another user at the
// partial file path is never resumed or written through and that a read-only
// partial file of this user still is.
func TestFetchURLPartialLinks(t *testing.T) {
	payload := []byte("payload that is longer than the other file")
	t.Run("a symlink is replaced", func(t *testing.T) {
		srv, _ := fetchServer(t, servePayload(payload))
		dir := t.TempDir()
		dest := filepath.Join(dir, "link.bin")
		victim := filepath.Join(dir, "victim")
		if err := os.WriteFile(victim, []byte("victim data"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		if err := os.Symlink(victim, partPath(dest)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		opts := fetchOptions(srv)
		opts.WantDigest = fetchDigest(payload)
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
		assertFile(t, victim, []byte("victim data"))
	})
	t.Run("a symlink swapped in before the rename is not followed", func(t *testing.T) {
		srv, _ := fetchServer(t, servePayload(payload))
		dir := t.TempDir()
		dest := filepath.Join(dir, "swap.bin")
		victim := filepath.Join(dir, "victim")
		if err := os.WriteFile(victim, []byte("victim data"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		opts := fetchOptions(srv)
		opts.HTTPClient = eofHookClient(srv, func() {
			part := partPath(dest)
			if err := os.Rename(part, part+".moved"); err != nil {
				t.Errorf("move partial: %v", err)
			}
			if err := os.Symlink(victim, part); err != nil {
				t.Errorf("symlink: %v", err)
			}
		})
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err == nil {
			t.Fatal("FetchURL succeeded through a symlink")
		}
		assertAbsent(t, dest)
		if info, err := os.Stat(victim); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("victim: %v, %v, want mode 0600", info, err)
		}
	})
	t.Run("a hard link is not resumed", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dir := t.TempDir()
		dest := filepath.Join(dir, "hard.bin")
		other := filepath.Join(dir, "other")
		if err := os.WriteFile(other, payload[:5], 0o600); err != nil {
			t.Fatalf("write other: %v", err)
		}
		if err := os.Link(other, partPath(dest)); err != nil {
			t.Fatalf("link: %v", err)
		}
		opts := fetchOptions(srv)
		opts.WantDigest = fetchDigest(payload)
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
		assertFile(t, other, payload[:5])
		if got := rec.seen(); !slices.Equal(got, []string{""}) {
			t.Errorf("Range headers = %q, want one request without Range", got)
		}
	})
	t.Run("a partial file of another user is not resumed", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "foreign.bin")
		seedPart(t, dest, payload[:5], 0o600)
		orig := geteuid
		t.Cleanup(func() { geteuid = orig })
		geteuid = func() int { return orig() + 1 }
		opts := fetchOptions(srv)
		opts.WantDigest = fetchDigest(payload)
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
		if got := rec.seen(); !slices.Equal(got, []string{""}) {
			t.Errorf("Range headers = %q, want one request without Range", got)
		}
	})
	t.Run("a partial file the owner cannot read is replaced", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "unreadable.bin")
		seedPart(t, dest, payload[:5], 0o200)
		opts := fetchOptions(srv)
		opts.WantDigest = fetchDigest(payload)
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
		if got := rec.seen(); !slices.Equal(got, []string{""}) {
			t.Errorf("Range headers = %q, want one request without Range", got)
		}
	})
	t.Run("a read-only partial file is resumed", func(t *testing.T) {
		srv, rec := fetchServer(t, servePayload(payload))
		dest := filepath.Join(t.TempDir(), "readonly.bin")
		seedPart(t, dest, payload[:5], 0o400)
		opts := fetchOptions(srv)
		opts.WantDigest = fetchDigest(payload)
		if _, err := FetchURL(context.Background(), srv.URL, dest, opts); err != nil {
			t.Fatalf("FetchURL: %v", err)
		}
		assertFile(t, dest, payload)
		if got := rec.seen(); !slices.Equal(got, []string{"bytes=5-"}) {
			t.Errorf("Range headers = %q, want one resumed request", got)
		}
	})
}

// Test_downloadOncePartialCannotBeDropped checks that a failed removal of a
// partial file that must go fails the attempt instead of being ignored.
func Test_downloadOncePartialCannotBeDropped(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "416", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes */5")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		}},
		{name: "206 that does not continue it", handler: func(w http.ResponseWriter,
			_ *http.Request) {
			w.Header().Set("Content-Range", "bytes 3-4/5")
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("de"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := fetchServer(t, tt.handler)
			dest := filepath.Join(t.TempDir(), "drop.bin")
			// A non-empty directory cannot be removed, even by root.
			keep := filepath.Join(partPath(dest), "keep")
			if err := os.MkdirAll(keep, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			opts := fetchOptions(srv)
			err := callDownloadOnce(context.Background(), &opts, srv.URL, dest)
			if err == nil || !strings.Contains(err.Error(), "remove partial file") {
				t.Fatalf("downloadOnce() error = %v, want the removal error", err)
			}
		})
	}
	t.Run("digest mismatch", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root removes files from a read-only directory")
		}
		payload := []byte("mismatched payload")
		srv, _ := fetchServer(t, servePayload(payload))
		dir := t.TempDir()
		dest := filepath.Join(dir, "mismatch.bin")
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		opts := fetchOptions(srv)
		opts.WantDigest = strings.Repeat("0", 64)
		opts.HTTPClient = eofHookClient(srv, func() { _ = os.Chmod(dir, 0o500) })
		err := callDownloadOnce(context.Background(), &opts, srv.URL, dest)
		var stop *stopRetry
		// errors.Is must still find the mismatch once Retry wraps it in a cancellation.
		if !errors.Is(err, errDigestMismatch) ||
			!strings.Contains(err.Error(), "remove partial file") ||
			errors.As(err, &stop) {
			t.Fatalf("downloadOnce() error = %v, want a retryable mismatch", err)
		}
	})
}

func Test_rangeEnd(t *testing.T) {
	tests := []struct {
		header   string
		offset   int64
		wantSize int64
		wantOK   bool
	}{
		{"bytes 3-9/10", 3, 10, true},
		{"BYTES 3-9/10", 3, 10, true},
		{"bytes 0-9/10", 0, 10, true},
		{"bytes 0-9/10", 3, 0, false},
		{"bytes 3-8/10", 3, 0, false},
		{"bytes 3-2/3", 3, 0, false},
		{"bytes 3-9/*", 3, 0, false},
		{"items 3-9/10", 3, 0, false},
		{"bytes3-9/10", 3, 0, false},
		{"bytes 3-9", 3, 0, false},
		{"bytes 3/10", 3, 0, false},
		{"bytes 0-9223372036854775807/-9223372036854775808", 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.header, func(t *testing.T) {
			size, ok := rangeEnd(tt.header, tt.offset)
			if ok != tt.wantOK || ok && size != tt.wantSize {
				t.Errorf("rangeEnd(%q, %d) = %d, %v; want %d, %v", tt.header, tt.offset,
					size, ok, tt.wantSize, tt.wantOK)
			}
		})
	}
}

func Test_unsatisfiedSize(t *testing.T) {
	tests := []struct {
		header   string
		wantSize int64
		wantOK   bool
	}{
		{"bytes */10", 10, true},
		{"Bytes */10", 10, true},
		{"bytes 0-9/10", 0, false},
		{"bytes */x", 0, false},
		{"items */10", 0, false},
		{"", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.header, func(t *testing.T) {
			size, ok := unsatisfiedSize(tt.header)
			if ok != tt.wantOK || ok && size != tt.wantSize {
				t.Errorf("unsatisfiedSize(%q) = %d, %v; want %d, %v", tt.header, size, ok,
					tt.wantSize, tt.wantOK)
			}
		})
	}
}
