// cspell:ignore rawhex defaultdest slashpayload
package ci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseDigest(t *testing.T) {
	if got := parseDigest("sha256:abc"); got != "abc" {
		t.Errorf("parseDigest returned %q", got)
	}
	if got := parseDigest("md5:abc"); got != "" { // DevSkim: ignore DS126858
		t.Errorf("non-sha256 digest must be dropped, got %q", got)
	}
	if got := parseDigest(""); got != "" {
		t.Errorf("empty digest must remain empty, got %q", got)
	}
}

func TestFetchGitHubReleaseHappyPath(t *testing.T) {
	payload := []byte("hello world payload")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	assetName := "ansible-11-001.AppImage"
	var assetURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/owner/repo/releases/latest",
		func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "Bearer secret" {
				t.Errorf("missing/invalid auth header: %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1",
				"assets": []map[string]any{{
					"name":   assetName,
					"url":    assetURL,
					"digest": digest,
				}},
			})
		})
	mux.HandleFunc("/asset",
		func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Accept"); got != "application/octet-stream" {
				t.Errorf("bad Accept: %q", got)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer secret" {
				t.Errorf("bad auth on download: %q", got)
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			_, _ = w.Write(payload)
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	assetURL = srv.URL + "/asset"
	dest := t.TempDir()
	path, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "owner/repo",
		AssetName:     assetName,
		DestDir:       dest,
		Token:         "secret",
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout: -1, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	})
	if err != nil {
		t.Fatalf("FetchGitHubRelease: %v", err)
	}
	if path != filepath.Join(dest, assetName) {
		t.Errorf("unexpected dest path: %s", path)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read downloaded: %v", err)
	}
	if string(got) != string(payload) {
		t.Errorf("payload mismatch: %q", got)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("unexpected mode: %v", info.Mode())
	}
}

func TestFetchGitHubReleaseTrailingSlash(t *testing.T) {
	assetName := "slash-test.bin"
	payload := []byte("slashpayload")
	var assetURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/owner/repo/releases/latest",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1",
				"assets": []map[string]any{{
					"name": assetName,
					"url":  assetURL,
				}},
			})
		})
	mux.HandleFunc("/asset",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			_, _ = w.Write(payload)
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	assetURL = srv.URL + "/asset"
	dest := t.TempDir()
	_, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "owner/repo",
		AssetName:     assetName,
		DestDir:       dest,
		APIBaseURL:    srv.URL + "/",
		NoProgressBar: true,

		StallTimeout: -1,
		HTTPClient:   srv.Client(), BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	})
	if err != nil {
		t.Fatalf("trailing slash in APIBaseURL caused error: %v", err)
	}
}

func TestFetchGitHubReleaseDigestMismatch(t *testing.T) {
	payload := []byte("real payload")
	assetName := "asset.bin"
	var assetURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/owner/repo/releases/tags/v2",
		func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v2",
				"assets": []map[string]any{{
					"name":   assetName,
					"url":    assetURL,
					"digest": "sha256:" + strings.Repeat("0", 64),
				}},
			})
		})
	mux.HandleFunc("/asset",
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(payload)
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	assetURL = srv.URL + "/asset"
	_, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "owner/repo",
		Tag:           "v2",
		AssetName:     assetName,
		DestDir:       t.TempDir(),
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout: -1, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	})
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("expected digest mismatch error, got %v", err)
	}
}

func TestFetchGitHubReleaseFallback(t *testing.T) {
	dest := t.TempDir()
	existing := filepath.Join(dest, "asset.bin")
	if err := os.WriteFile(existing, []byte("cached"), 0o755); err != nil {
		t.Fatalf("seed existing: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/",
		func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	path, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "owner/repo",
		AssetName:     "asset.bin",
		DestDir:       dest,
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout:       -1,
		FallbackToExisting: true, BackoffOptions: BackoffOptions{
			MaxRetriesTime: 20 * time.Millisecond,
			BackoffInitial: 10 * time.Millisecond,
			BackoffStep:    10 * time.Millisecond,
			BackoffCap:     10 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("fallback path must not error, got %v", err)
	}
	if path != existing {
		t.Errorf("expected fallback path %s, got %s", existing, path)
	}
}

func TestFetchGitHubReleaseStallWatchdog(t *testing.T) {
	assetName := "slow.bin"
	release := make(chan struct{})
	var assetURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/owner/repo/releases/latest",
		func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1",
				"assets": []map[string]any{{
					"name": assetName,
					"url":  assetURL,
				}},
			})
		})
	mux.HandleFunc("/slow",
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				_, _ = w.Write([]byte{'x'})
				f.Flush()
			}
			<-release
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	assetURL = srv.URL + "/slow"
	defer close(release)
	_, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "owner/repo",
		AssetName:     assetName,
		DestDir:       t.TempDir(),
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout: 200 * time.Millisecond,
		StallLimit:   1024, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	})
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("expected stalled error, got %v", err)
	}
}

func TestFetchGitHubRelease(t *testing.T) {
	dir := t.TempDir()
	blockerPath := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blockerPath, []byte("x"), 0o644); err != nil {
		t.Fatalf("seed blocker: %v", err)
	}
	type args struct {
		ctx  context.Context
		opts FetchOptions
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		errSub  string
	}{
		{
			name: "empty repo rejected",
			args: args{
				ctx: context.Background(),
				opts: FetchOptions{
					AssetName: "x.bin",
					DestDir:   dir,
				},
			},
			wantErr: true,
			errSub:  "repo: missing required option",
		},
		{
			name: "repo without slash rejected",
			args: args{
				ctx: context.Background(),
				opts: FetchOptions{
					Repo:      "owner",
					AssetName: "x.bin",
					DestDir:   dir,
				},
			},
			wantErr: true,
			errSub:  "owner/name",
		},
		{
			name: "empty asset name rejected",
			args: args{
				ctx: context.Background(),
				opts: FetchOptions{
					Repo:    "owner/repo",
					DestDir: dir,
				},
			},
			wantErr: true,
			errSub:  "asset: missing required option",
		},
		{
			name: "mkdir failure on dest under a file",
			args: args{
				ctx: context.Background(),
				opts: FetchOptions{
					Repo:      "owner/repo",
					AssetName: "x.bin",
					DestDir:   filepath.Join(blockerPath, "sub"),
				},
			},
			wantErr: true,
			errSub:  "mkdir",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := FetchGitHubRelease(tt.args.ctx, tt.args.opts)
			if (err != nil) != tt.wantErr {
				t.Errorf("FetchGitHubRelease() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errSub != "" && !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("FetchGitHubRelease() error = %v, want substring %q", err, tt.errSub)
			}
		})
	}
}

func TestFetchGitHubReleaseSkipDownload(t *testing.T) {
	payload := []byte("already there")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	assetName := "cached.bin"
	dest := t.TempDir()
	existing := filepath.Join(dest, assetName)
	if err := os.WriteFile(existing, payload, 0o755); err != nil {
		t.Fatalf("seed existing: %v", err)
	}
	var assetURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/latest",
		func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1",
				"assets": []map[string]any{{
					"name":   assetName,
					"url":    assetURL,
					"digest": digest,
				}},
			})
		})
	mux.HandleFunc("/asset",
		func(_ http.ResponseWriter, _ *http.Request) {
			t.Errorf("download must be skipped when local digest matches")
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	assetURL = srv.URL + "/asset"
	var stdout, stderr bytes.Buffer
	path, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "o/r",
		AssetName:     assetName,
		DestDir:       dest,
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout: -1,
		Stdout:       &stdout,
		Stderr:       &stderr, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	})
	if err != nil {
		t.Fatalf("FetchGitHubRelease: %v", err)
	}
	if path != existing {
		t.Errorf("expected %s, got %s", existing, path)
	}
	if !strings.Contains(stdout.String(), "up to date") {
		t.Errorf("expected skip log, got %q", stdout.String())
	}
}

func TestFetchGitHubReleaseDownloadFallback(t *testing.T) {
	dest := t.TempDir()
	existing := filepath.Join(dest, "asset.bin")
	if err := os.WriteFile(existing, []byte("cached"), 0o755); err != nil {
		t.Fatalf("seed existing: %v", err)
	}
	var assetURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/latest",
		func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1",
				"assets": []map[string]any{{
					"name": "asset.bin",
					"url":  assetURL,
				}},
			})
		})
	mux.HandleFunc("/asset",
		func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	assetURL = srv.URL + "/asset"
	var stderr bytes.Buffer
	path, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "o/r",
		AssetName:     "asset.bin",
		DestDir:       dest,
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout:       -1,
		FallbackToExisting: true,
		Stderr:             &stderr, BackoffOptions: BackoffOptions{
			MaxRetriesTime: 10 * time.Millisecond,
			BackoffInitial: 5 * time.Millisecond,
			BackoffStep:    5 * time.Millisecond,
			BackoffCap:     5 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("expected fallback to existing, got %v", err)
	}
	if path != existing {
		t.Errorf("expected %s, got %s", existing, path)
	}
	if !strings.Contains(stderr.String(), "download failed, using existing binary") {
		t.Errorf("expected fallback log, got %q", stderr.String())
	}
}

func TestFetchGitHubReleaseFallbackNoExisting(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/",
		func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	_, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "o/r",
		AssetName:     "asset.bin",
		DestDir:       t.TempDir(),
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout:       -1,
		FallbackToExisting: true, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	})
	if err == nil {
		t.Fatalf("expected error when fallback target does not exist")
	}
}

// TestFetchGitHubReleaseEmptyAssetURL covers the branch in FetchGitHubRelease
// that rejects a release payload whose matched asset carries no download URL,
// once past the digest short-circuit.
func TestFetchGitHubReleaseEmptyAssetURL(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/latest",
		func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1",
				"assets": []map[string]any{{
					"name": "asset.bin",
					"url":  "",
				}},
			})
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	_, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "o/r",
		AssetName:     "asset.bin",
		DestDir:       t.TempDir(),
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout: -1, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	})
	if err == nil || !strings.Contains(err.Error(), "empty asset URL") {
		t.Fatalf("expected empty asset URL error, got %v", err)
	}
}

func TestFetchGitHubReleaseDefaultDestDir(t *testing.T) {
	payload := []byte("body")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	assetName := "defaultdest.bin"
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	tmpWD := t.TempDir()
	defer func() {
		_ = os.Chdir(wd)
	}()
	if err := os.Chdir(tmpWD); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	var assetURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/latest",
		func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1",
				"assets": []map[string]any{{
					"name":   assetName,
					"url":    assetURL,
					"digest": digest,
				}},
			})
		})
	mux.HandleFunc("/asset",
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(payload)
		})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	assetURL = srv.URL + "/asset"
	path, err := FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:          "o/r",
		AssetName:     assetName,
		APIBaseURL:    srv.URL,
		NoProgressBar: true,

		StallTimeout: -1, BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
	})
	if err != nil {
		t.Fatalf("FetchGitHubRelease: %v", err)
	}
	want := filepath.Join(tmpWD, assetName)
	if path != want {
		t.Errorf("expected default dest %s, got %s", want, path)
	}
}

// TestFetchGitHubReleaseGetwdError covers the os.Getwd failure branch: chdir
// into a temporary directory, remove it, then call FetchGitHubRelease with an
// empty DestDir so the working directory has to be resolved.
func TestFetchGitHubReleaseGetwdError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("getwd-via-deleted-cwd trick is linux-specific")
	}
	tmp, err := os.MkdirTemp("", "getwd")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(wd)
		_ = os.RemoveAll(tmp)
	})
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("chdir into tmp: %v", err)
	}
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatalf("remove tmp: %v", err)
	}
	// Working directory inode is now orphaned; os.Getwd() returns ENOENT.
	_, err = FetchGitHubRelease(context.Background(), FetchOptions{
		Repo:      "owner/repo",
		AssetName: "asset.bin",
	})
	if err == nil || !strings.Contains(err.Error(), "resolve working directory") {
		t.Fatalf("expected resolve working directory error, got %v", err)
	}
}

// lookupServer answers every release lookup with handle and serves payload at
// /asset; the counter holds the number of lookups.
func lookupServer(t *testing.T, payload []byte,
	handle func(http.ResponseWriter, *http.Request)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var lookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		if r.URL.Path == "/asset" {
			_, _ = w.Write(payload)
			return
		}
		lookups.Add(1)
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &lookups
}

// writeRelease answers with a release whose single asset is served by the same
// server.
func writeRelease(w http.ResponseWriter, r *http.Request, name, digest string) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"tag_name": "v1",
		"assets": []map[string]any{{
			"name":   name,
			"url":    "http://" + r.Host + "/asset", // DevSkim: ignore DS137138
			"digest": digest,
		}},
	})
}

// lookupOptions aims FetchGitHubRelease at srv with a budget that would repeat a
// failing lookup many times.
func lookupOptions(t *testing.T, srv *httptest.Server) FetchOptions {
	return FetchOptions{
		Repo: "o/r", AssetName: "asset.bin", DestDir: t.TempDir(),
		APIBaseURL: srv.URL, HTTPClient: srv.Client(), NoProgressBar: true,
		StallTimeout: -1, Stderr: io.Discard,
		BackoffOptions: BackoffOptions{MaxRetriesTime: 50 * time.Millisecond,
			BackoffInitial: time.Millisecond, BackoffStep: time.Millisecond,
			BackoffCap: time.Millisecond},
	}
}

// TestFetchGitHubReleaseNoRetryOnClientError checks that a lookup answered with a
// client error or without the asset fails at once instead of retrying.
func TestFetchGitHubReleaseNoRetryOnClientError(t *testing.T) {
	tests := []struct {
		name   string
		status int
		errSub string
	}{
		{name: "unauthorized", status: http.StatusUnauthorized, errSub: "GitHub API 401"},
		{name: "forbidden", status: http.StatusForbidden, errSub: "GitHub API 403"},
		{name: "not found", status: http.StatusNotFound, errSub: "GitHub API 404"},
		{name: "asset missing",
			errSub: `asset "asset.bin" not found in release latest of o/r`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, lookups := lookupServer(t, nil, func(w http.ResponseWriter,
				r *http.Request) {
				if tt.status != 0 {
					http.Error(w, "denied", tt.status)
					return
				}
				writeRelease(w, r, "other.bin", "")
			})
			_, err := FetchGitHubRelease(context.Background(), lookupOptions(t, srv))
			if err == nil || !strings.Contains(err.Error(), tt.errSub) {
				t.Errorf("error = %v, want substring %q", err, tt.errSub)
			}
			if got := lookups.Load(); got != 1 {
				t.Errorf("lookups = %d, want 1", got)
			}
		})
	}
}

// TestFetchGitHubReleaseEscapesTag checks that a tag with "/" and "#" reaches the
// API as one escaped path segment.
func TestFetchGitHubReleaseEscapesTag(t *testing.T) {
	t.Run("invalid tag before mkdir or fallback", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "asset"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		calls := 0
		h := &http.Client{Transport: testRoundTrip(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
		})}
		missing := filepath.Join(dir, "new")
		for _, dest := range []string{missing, dir} {
			for _, tag := range []string{"..", "v1//x", "x/../y", "a\x7f", "\xff"} {
				path, err := FetchGitHubRelease(context.Background(), FetchOptions{
					Repo: "o/r", Tag: tag, AssetName: "asset", DestDir: dest,
					HTTPClient: h, FallbackToExisting: true, Stderr: io.Discard,
				})
				if err == nil || !strings.Contains(err.Error(), "tag") || path != "" {
					t.Errorf("tag %q: path %q, err %v", tag, path, err)
				}
			}
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) || calls != 0 {
			t.Errorf("stat = %v, requests = %d", err, calls)
		}
	})
	payload := []byte("tagged")
	srv, _ := lookupServer(t, payload, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/repos/o/r/releases/tags/v1%2Fx%23y" {
			http.Error(w, "wrong path "+r.URL.EscapedPath(), http.StatusNotFound)
			return
		}
		writeRelease(w, r, "asset.bin", "")
	})
	opts := lookupOptions(t, srv)
	opts.Tag = "v1/x#y"
	ciMode := false
	opts.CIMode = &ciMode
	path, err := FetchGitHubRelease(context.Background(), opts)
	if err != nil {
		t.Fatalf("FetchGitHubRelease: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != string(payload) {
		t.Errorf("downloaded %q, %v, want %q", got, err, payload)
	}
}

// TestFetchGitHubReleaseRetryAfter checks that a rate-limited lookup waits the
// server's Retry-After on top of the backoff.
func TestFetchGitHubReleaseRetryAfter(t *testing.T) {
	var waits []time.Duration
	original := retryWait
	retryWait = func(_ context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		return nil
	}
	t.Cleanup(func() { retryWait = original })
	var calls atomic.Int32
	srv, _ := lookupServer(t, []byte("limited"), func(w http.ResponseWriter,
		r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		writeRelease(w, r, "asset.bin", "")
	})
	opts := lookupOptions(t, srv)
	opts.MaxRetriesTime = time.Minute
	var stderr bytes.Buffer
	opts.Stderr = &stderr
	if _, err := FetchGitHubRelease(context.Background(), opts); err != nil {
		t.Fatalf("FetchGitHubRelease: %v", err)
	}
	// The log includes the server pause so users can account for the full delay.
	line := "==> GitHub GET failed: GitHub API 429: slow down, sleep 2.001s,"
	if !strings.Contains(stderr.String(), line) {
		t.Errorf("stderr = %q, want the lookup retry line %q", stderr.String(), line)
	}
	if want := 2*time.Second + time.Millisecond; len(waits) == 0 || waits[0] != want {
		t.Errorf("waits = %v, want the first one to be %s", waits, want)
	}
}

// TestFetchGitHubReleaseMetadataStall checks that a release lookup whose body goes
// silent fails with the response watchdog instead of hanging.
func TestFetchGitHubReleaseMetadataStall(t *testing.T) {
	original := responseStallTimeout
	responseStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { responseStallTimeout = original })
	srv, _ := lookupServer(t, nil, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":`))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	opts := lookupOptions(t, srv)
	opts.MaxRetriesTime = -1
	// The deadline only bounds a hang; the watchdog fires long before it.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := FetchGitHubRelease(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "response stalled") {
		t.Errorf("error = %v, want the response watchdog", err)
	}
}

func Test_parseDigest(t *testing.T) {
	type args struct {
		raw string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "empty stays empty",
			args: args{raw: ""},
			want: "",
		},
		{
			name: "sha256 prefix stripped",
			args: args{raw: "sha256:" + strings.Repeat("a", 64)},
			want: strings.Repeat("a", 64),
		},
		{
			name: "non-sha256 prefix dropped",
			args: args{raw: "md5:abc"}, // DevSkim: ignore DS126858
			want: "",
		},
		{
			name: "no prefix dropped",
			args: args{raw: "rawhex"},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseDigest(tt.args.raw); got != tt.want {
				t.Errorf("parseDigest() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_tagLabel(t *testing.T) {
	type args struct {
		tag string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "empty tag maps to latest",
			args: args{tag: ""},
			want: "latest",
		},
		{
			name: "non-empty tag passes through",
			args: args{tag: "v1.2.3"},
			want: "v1.2.3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tagLabel(tt.args.tag); got != tt.want {
				t.Errorf("tagLabel() = %v, want %v", got, tt.want)
			}
		})
	}
}
