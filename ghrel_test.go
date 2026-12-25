// cspell:ignore rawhex defaultdest slashpayload
package ci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

	"golang.org/x/sys/unix"
)

func TestParseDigest(t *testing.T) {
	hex64 := strings.Repeat("Ab", 32)
	if got, err := parseDigest("sha256:" + hex64); err != nil ||
		got != strings.ToLower(hex64) {
		t.Errorf("parseDigest returned %q, %v", got, err)
	}
	for _, raw := range []string{"sha256:abc", "sha512:" + hex64, hex64} {
		if got, err := parseDigest(raw); err == nil {
			t.Errorf("parseDigest(%q) = %q, want an error", raw, got)
		}
	}
	if got, err := parseDigest(""); err != nil || got != "" {
		t.Errorf("empty digest must remain empty, got %q, %v", got, err)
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
		tag    string
	}{
		{name: "unauthorized", status: http.StatusUnauthorized, errSub: "GitHub API 401"},
		{name: "forbidden", status: http.StatusForbidden, errSub: "GitHub API 403"},
		{name: "not found", status: http.StatusNotFound, errSub: "GitHub API 404"},
		{name: "asset missing",
			errSub: `asset "asset.bin" not found in release latest of o/r`},
		{name: "asset missing in tag", tag: "v9",
			errSub: `asset "asset.bin" not found in release v9 of o/r`},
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
			opts := lookupOptions(t, srv)
			opts.Tag = tt.tag
			_, err := FetchGitHubRelease(context.Background(), opts)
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
		name    string
		args    args
		want    string
		wantErr bool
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
			name: "upper case hex lowered",
			args: args{raw: "sha256:" + strings.Repeat("A", 64)},
			want: strings.Repeat("a", 64),
		},
		{
			name:    "empty sha256 value rejected",
			args:    args{raw: "sha256:"},
			wantErr: true,
		},
		{
			name:    "short sha256 value rejected",
			args:    args{raw: "sha256:abc"},
			wantErr: true,
		},
		{
			name:    "non-hex sha256 value rejected",
			args:    args{raw: "sha256:" + strings.Repeat("x", 64)},
			wantErr: true,
		},
		{
			name:    "non-sha256 prefix rejected",
			args:    args{raw: "sha512:" + strings.Repeat("a", 64)},
			wantErr: true,
		},
		{
			name:    "no prefix rejected",
			args:    args{raw: strings.Repeat("a", 64)},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDigest(tt.args.raw)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("parseDigest() = %q, %v, want %q, error %v", got, err, tt.want,
					tt.wantErr)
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

// assetServer serves payload at /asset and answers other paths with handle; the
// counter holds the number of asset requests.
func assetServer(t *testing.T, payload []byte,
	handle func(http.ResponseWriter, *http.Request)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var assets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		if r.URL.Path == "/asset" {
			assets.Add(1)
			_, _ = w.Write(payload)
			return
		}
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &assets
}

// writeAsset answers with a release whose single asset.bin has the given URL and
// digest.
func writeAsset(w http.ResponseWriter, u, digest string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v1",
		"assets": []map[string]any{{"name": "asset.bin", "url": u, "digest": digest}}})
}

// seedAsset writes an existing asset.bin into dir and returns its path.
func seedAsset(t *testing.T, dir string, body []byte) string {
	t.Helper()
	path := filepath.Join(dir, "asset.bin")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return path
}

// assertUnchanged fails unless the file at path still holds body.
func assertUnchanged(t *testing.T, path string, body []byte) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != string(body) {
		t.Errorf("existing file = %q, %v, want %q", got, err, body)
	}
}

// ghrelCancelWriter cancels the operation from inside a notice write.
type ghrelCancelWriter struct{ cancel context.CancelFunc }

func (w ghrelCancelWriter) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

// ghrelFailWriter fails every write.
type ghrelFailWriter struct{}

func (ghrelFailWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

// TestFetchGitHubReleaseAssetOrigin checks that an asset URL off the API origin or
// with credentials fails before any asset request and never falls back.
func TestFetchGitHubReleaseAssetOrigin(t *testing.T) {
	foreign, foreignHits := assetServer(t, []byte("foreign"), http.NotFound)
	for _, raw := range []string{foreign.URL + "/asset", "/asset", "blob:asset",
		"http://user@HOST/asset"} { // DevSkim: ignore DS137138
		srv, hits := assetServer(t, []byte("new"), func(w http.ResponseWriter,
			r *http.Request) {
			writeAsset(w, strings.ReplaceAll(raw, "HOST", r.Host), "")
		})
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		old := seedAsset(t, opts.DestDir, []byte("old"))
		path, err := FetchGitHubRelease(context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "API origin") ||
			strings.Contains(err.Error(), "://") || path != "" {
			t.Errorf("url %q: path %q, err %v", raw, path, err)
		}
		if got := hits.Load(); got != 0 {
			t.Errorf("url %q: asset requests = %d", raw, got)
		}
		assertUnchanged(t, old, []byte("old"))
	}
	if got := foreignHits.Load(); got != 0 {
		t.Errorf("foreign server got %d requests", got)
	}
}

// TestFetchGitHubReleaseInvalidAssetName checks that an asset name that is not a
// single path segment fails before mkdir, requests and fallback.
func TestFetchGitHubReleaseInvalidAssetName(t *testing.T) {
	calls := 0
	h := &http.Client{Transport: testRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
	})}
	missing := filepath.Join(t.TempDir(), "new")
	for _, name := range []string{".", "..", "a/b", "../x", "/abs", "a\x00b", "a\nb",
		"\xff", "..\\x", "a\\b"} {
		path, err := FetchGitHubRelease(context.Background(), FetchOptions{
			Repo: "o/r", AssetName: name, DestDir: missing, HTTPClient: h,
			FallbackToExisting: true, Stderr: io.Discard,
		})
		if err == nil || !strings.Contains(err.Error(), "asset name") || path != "" {
			t.Errorf("name %q: path %q, err %v", name, path, err)
		}
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) || calls != 0 {
		t.Errorf("stat = %v, requests = %d", err, calls)
	}
}

// TestFetchReleaseExplicitEmptyTag checks that WithFetchTag("") fails before mkdir,
// requests and fallback.
func TestFetchReleaseExplicitEmptyTag(t *testing.T) {
	calls := 0
	h := &http.Client{Transport: testRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
	})}
	c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubAnonymous(true),
		WithGitHubHTTPClient(h), WithGitHubStderr(io.Discard))
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}
	dir := t.TempDir()
	seedAsset(t, dir, []byte("old"))
	missing := filepath.Join(dir, "new")
	for _, dest := range []string{missing, dir} {
		path, err := c.FetchRelease(context.Background(), WithFetchTag(""),
			WithFetchAsset("asset.bin"), WithFetchDestDir(dest), WithFetchFallback(true))
		if err == nil || !strings.Contains(err.Error(), "invalid tag") || path != "" {
			t.Errorf("dest %q: path %q, err %v", dest, path, err)
		}
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) || calls != 0 {
		t.Errorf("stat = %v, requests = %d", err, calls)
	}
}

// TestFetchGitHubReleaseRelativeDestDir checks that a relative DestDir gives an
// absolute path under the working directory.
func TestFetchGitHubReleaseRelativeDestDir(t *testing.T) {
	payload := []byte("relative")
	srv, _ := assetServer(t, payload, func(w http.ResponseWriter, r *http.Request) {
		writeRelease(w, r, "asset.bin", "")
	})
	opts := lookupOptions(t, srv)
	wd := t.TempDir()
	t.Chdir(wd)
	opts.DestDir = "bin"
	path, err := FetchGitHubRelease(context.Background(), opts)
	physical, evalErr := filepath.EvalSymlinks(wd)
	want := filepath.Join(physical, "bin", "asset.bin")
	if evalErr != nil || err != nil || path != want {
		t.Fatalf("path %q, err %v, eval err %v, want %q", path, err, evalErr, want)
	}
	assertUnchanged(t, path, payload)
}

// TestFetchGitHubReleaseSymlinkedWorkDir checks that ".." in DestDir is resolved as
// by the system: after the real working directory entered through a symlink and
// after a symlink inside DestDir.
//
// A symlink after the last ".." stays in the path.
func TestFetchGitHubReleaseSymlinkedWorkDir(t *testing.T) {
	payload := []byte("physical")
	srv, _ := assetServer(t, payload, func(w http.ResponseWriter, r *http.Request) {
		writeRelease(w, r, "asset.bin", "")
	})
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	physical := filepath.Join(root, "data", "run")
	link := filepath.Join(root, "ci", "job")
	for _, dir := range []string{physical, filepath.Dir(link)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.Symlink(physical, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	t.Chdir(link)
	// A shell keeps the logical path in PWD, which os.Getwd would return.
	t.Setenv("PWD", link)
	// sdk leads to another tree, so ".." after it leaves that tree.
	other := filepath.Join(root, "opt", "v1")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sdk := filepath.Join(root, "data", "sdk")
	if err := os.Symlink(other, sdk); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Literal paths: filepath.Join would drop "sdk/.." itself.
	for _, tc := range []struct{ dir, want string }{
		{"../bin", filepath.Join(root, "data", "bin")},
		{"../sdk/../rel", filepath.Join(root, "opt", "rel")},
		{sdk + "/../abs", filepath.Join(root, "opt", "abs")},
		{"../sdk", sdk},
		{sdk, sdk},
		{"../sdk/./kept/", filepath.Join(sdk, "kept")},
	} {
		opts := lookupOptions(t, srv)
		opts.DestDir = tc.dir
		path, err := FetchGitHubRelease(context.Background(), opts)
		if want := filepath.Join(tc.want, "asset.bin"); err != nil || path != want {
			t.Errorf("%s: path %q, err %v, want %q", tc.dir, path, err, want)
			continue
		}
		assertUnchanged(t, path, payload)
	}
	for _, logical := range []string{filepath.Join(root, "ci", "bin"),
		filepath.Join(root, "data", "rel"), filepath.Join(root, "data", "abs")} {
		if _, err := os.Lstat(logical); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("lexical target %s: %v, want not exist", logical, err)
		}
	}
	// A directory before ".." that vanished after MkdirAll cannot be resolved.
	orig := fetchMkdirAll
	fetchMkdirAll = func(string, os.FileMode) error { return nil }
	t.Cleanup(func() { fetchMkdirAll = orig })
	opts := lookupOptions(t, srv)
	opts.DestDir = filepath.Join(root, "missing") + "/../bin"
	if path, err := FetchGitHubRelease(context.Background(), opts); err == nil ||
		!strings.Contains(err.Error(), "resolve") || path != "" {
		t.Errorf("missing dir: path %q, err %v, want resolve error", path, err)
	}
}

// TestFetchGitHubReleaseRegularFileOnly checks that only a regular file at the
// destination is reused or kept: a final symlink is replaced by the download, and a
// FIFO or a symlink is no fallback.
func TestFetchGitHubReleaseRegularFileOnly(t *testing.T) {
	payload := []byte("fresh")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	t.Run("final symlink is replaced", func(t *testing.T) {
		srv, hits := assetServer(t, payload, func(w http.ResponseWriter, r *http.Request) {
			writeRelease(w, r, "asset.bin", digest)
		})
		opts := lookupOptions(t, srv)
		target := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(target, payload, 0o644); err != nil {
			t.Fatalf("seed target: %v", err)
		}
		dest := filepath.Join(opts.DestDir, "asset.bin")
		if err := os.Symlink(target, dest); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		var stdout bytes.Buffer
		opts.Stdout = &stdout
		path, err := FetchGitHubRelease(context.Background(), opts)
		if err != nil || path != dest || hits.Load() != 1 || stdout.Len() != 0 {
			t.Fatalf("path %q, err %v, asset requests %d, stdout %q", path, err,
				hits.Load(), stdout.String())
		}
		if info, err := os.Lstat(dest); err != nil || !info.Mode().IsRegular() {
			t.Errorf("dest after download: %v, %v", info, err)
		}
		assertUnchanged(t, target, payload)
	})
	t.Run("no fallback to special files", func(t *testing.T) {
		srv, _ := assetServer(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "gone", http.StatusNotFound)
		})
		for _, kind := range []string{"fifo", "symlink"} {
			opts := lookupOptions(t, srv)
			opts.FallbackToExisting = true
			dest := filepath.Join(opts.DestDir, "asset.bin")
			var err error
			if kind == "fifo" {
				err = unix.Mkfifo(dest, 0o644)
			} else {
				err = os.Symlink(seedAsset(t, t.TempDir(), []byte("old")), dest)
			}
			if err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			path, err := FetchGitHubRelease(context.Background(), opts)
			if err == nil || !strings.Contains(err.Error(), "GitHub API 404") || path != "" {
				t.Errorf("%s: path %q, err %v, want the lookup error", kind, path, err)
			}
		}
	})
}

// TestFetchGitHubReleaseSkipVerify checks that SkipVerify downloads even over a
// matching local file and ignores a wrong or malformed digest.
func TestFetchGitHubReleaseSkipVerify(t *testing.T) {
	payload := []byte("unverified")
	sum := sha256.Sum256(payload)
	for _, digest := range []string{"sha256:" + hex.EncodeToString(sum[:]),
		"sha256:" + strings.Repeat("0", 64), "broken"} {
		srv, hits := assetServer(t, payload, func(w http.ResponseWriter, r *http.Request) {
			writeRelease(w, r, "asset.bin", digest)
		})
		opts := lookupOptions(t, srv)
		opts.SkipVerify = true
		var stdout bytes.Buffer
		opts.Stdout = &stdout
		old := seedAsset(t, opts.DestDir, payload)
		path, err := FetchGitHubRelease(context.Background(), opts)
		if err != nil || path != old || hits.Load() != 1 || stdout.Len() != 0 {
			t.Errorf("digest %q: path %q, err %v, asset requests %d, stdout %q",
				digest, path, err, hits.Load(), stdout.String())
		}
	}
}

// TestFetchGitHubReleaseInvalidDigest checks that a nonempty digest other than
// "sha256:" with 64 hex digits fails before the asset request and never falls back.
func TestFetchGitHubReleaseInvalidDigest(t *testing.T) {
	hex64 := strings.Repeat("ab", 32)
	for _, digest := range []string{"sha256:", "sha256:abc", "sha512:" + hex64, hex64,
		"sha256:" + strings.Repeat("x", 64), "sha3-256:" + hex64,
		"sha256:" + hex64 + "0"} {
		srv, hits := assetServer(t, []byte("new"), func(w http.ResponseWriter,
			r *http.Request) {
			writeRelease(w, r, "asset.bin", digest)
		})
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		old := seedAsset(t, opts.DestDir, []byte("old"))
		path, err := FetchGitHubRelease(context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "digest") || path != "" {
			t.Errorf("digest %q: path %q, err %v", digest, path, err)
		}
		if got := hits.Load(); got != 0 {
			t.Errorf("digest %q: asset requests = %d", digest, got)
		}
		assertUnchanged(t, old, []byte("old"))
	}
}

// TestFetchGitHubReleaseUppercaseDigest checks that the hex case of the digest
// matters neither for the download nor for reusing the local file.
func TestFetchGitHubReleaseUppercaseDigest(t *testing.T) {
	payload := []byte("upper")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + strings.ToUpper(hex.EncodeToString(sum[:]))
	srv, hits := assetServer(t, payload, func(w http.ResponseWriter, r *http.Request) {
		writeRelease(w, r, "asset.bin", digest)
	})
	opts := lookupOptions(t, srv)
	if path, err := FetchGitHubRelease(context.Background(), opts); err != nil ||
		hits.Load() != 1 {
		t.Fatalf("download: path %q, err %v, asset requests %d", path, err, hits.Load())
	}
	var stdout bytes.Buffer
	opts.Stdout = &stdout
	if _, err := FetchGitHubRelease(context.Background(), opts); err != nil ||
		hits.Load() != 1 || !strings.Contains(stdout.String(), "up to date") {
		t.Errorf("reuse: err %v, asset requests %d, stdout %q", err, hits.Load(),
			stdout.String())
	}
}

// TestFetchGitHubReleaseCancellation checks that a canceled context fails even when
// an existing file could be reused or kept as a fallback.
func TestFetchGitHubReleaseCancellation(t *testing.T) {
	payload := []byte("fresh")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	check := func(t *testing.T, path string, err error) {
		t.Helper()
		if !errors.Is(err, context.Canceled) || path != "" {
			t.Errorf("path %q, err %v, want cancellation", path, err)
		}
	}
	t.Run("before start", func(t *testing.T) {
		srv, lookups := lookupServer(t, payload, func(w http.ResponseWriter,
			r *http.Request) {
			writeRelease(w, r, "asset.bin", digest)
		})
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		old := seedAsset(t, opts.DestDir, payload)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		path, err := FetchGitHubRelease(ctx, opts)
		check(t, path, err)
		if got := lookups.Load(); got != 0 {
			t.Errorf("lookups = %d, want 0", got)
		}
		assertUnchanged(t, old, payload)
	})
	t.Run("during mkdir", func(t *testing.T) {
		for _, mkdirErr := range []error{nil, errors.New("mkdir failed")} {
			ctx, cancel := context.WithCancel(context.Background())
			orig := fetchMkdirAll
			fetchMkdirAll = func(path string, mode os.FileMode) error {
				cancel()
				if mkdirErr != nil {
					return mkdirErr
				}
				return orig(path, mode)
			}
			srv, lookups := lookupServer(t, payload, func(w http.ResponseWriter,
				r *http.Request) {
				writeRelease(w, r, "asset.bin", digest)
			})
			opts := lookupOptions(t, srv)
			opts.FallbackToExisting = true
			old := seedAsset(t, opts.DestDir, payload)
			path, err := FetchGitHubRelease(ctx, opts)
			fetchMkdirAll = orig
			check(t, path, err)
			if got := lookups.Load(); got != 0 {
				t.Errorf("mkdir error %v: lookups = %d, want 0", mkdirErr, got)
			}
			assertUnchanged(t, old, payload)
		}
	})
	t.Run("during lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv, _ := lookupServer(t, payload, func(w http.ResponseWriter, _ *http.Request) {
			cancel()
			http.Error(w, "boom", http.StatusInternalServerError)
		})
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		old := seedAsset(t, opts.DestDir, []byte("old"))
		path, err := FetchGitHubRelease(ctx, opts)
		check(t, path, err)
		assertUnchanged(t, old, []byte("old"))
	})
	t.Run("during lookup backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv, _ := lookupServer(t, payload, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		// The retry log line cancels before the wait, after a complete 500.
		opts.Stderr = ghrelCancelWriter{cancel}
		old := seedAsset(t, opts.DestDir, []byte("old"))
		path, err := FetchGitHubRelease(ctx, opts)
		check(t, path, err)
		if err == nil || !strings.Contains(err.Error(), "fetch release metadata") ||
			!strings.Contains(err.Error(), "last error") {
			t.Errorf("err %v, want lookup context and last error", err)
		}
		assertUnchanged(t, old, []byte("old"))
	})
	t.Run("during lookup without retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv, _ := lookupServer(t, payload, func(http.ResponseWriter, *http.Request) {})
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		// The transport answers 404 itself, so the error does not wrap the cause.
		opts.HTTPClient = &http.Client{Transport: testRoundTrip(
			func(r *http.Request) (*http.Response, error) {
				cancel()
				return &http.Response{StatusCode: http.StatusNotFound,
					Header: http.Header{}, Request: r,
					Body: io.NopCloser(strings.NewReader("gone"))}, nil
			})}
		old := seedAsset(t, opts.DestDir, []byte("old"))
		path, err := FetchGitHubRelease(ctx, opts)
		check(t, path, err)
		if err == nil || !strings.Contains(err.Error(), "GitHub API 404") {
			t.Errorf("err %v, want the lookup error kept", err)
		}
		assertUnchanged(t, old, []byte("old"))
	})
	t.Run("no local step after cancel", func(t *testing.T) {
		var stats atomic.Int32
		orig := fetchLstat
		fetchLstat = func(name string) (os.FileInfo, error) {
			stats.Add(1)
			return orig(name)
		}
		t.Cleanup(func() { fetchLstat = orig })
		sum := sha256.Sum256(payload)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		for _, tc := range []struct {
			name   string
			failed bool
			digest string
		}{
			{"failed lookup", true, ""},
			{"answer with digest", false, digest},
			{"answer without digest", false, ""},
		} {
			ctx, cancel := context.WithCancel(context.Background())
			// The transport answers itself and cancels before the body is read, so
			// the server only provides the API origin.
			srv, _ := lookupServer(t, payload, nil)
			opts := lookupOptions(t, srv)
			opts.FallbackToExisting = true
			opts.HTTPClient = &http.Client{Transport: testRoundTrip(
				func(r *http.Request) (*http.Response, error) {
					cancel()
					if tc.failed {
						return nil, errors.New("connection reset")
					}
					body, _ := json.Marshal(map[string]any{"tag_name": "v1",
						"assets": []map[string]any{{"name": "asset.bin",
							"url": srv.URL + "/asset", "digest": tc.digest}}})
					return &http.Response{StatusCode: http.StatusOK, Request: r,
						Header: http.Header{"Content-Type": {"application/json"}},
						Body:   io.NopCloser(bytes.NewReader(body))}, nil
				})}
			old := seedAsset(t, opts.DestDir, payload)
			part := filepath.Join(opts.DestDir, ".asset.bin.part")
			if err := os.WriteFile(part, []byte("part"), 0o644); err != nil {
				t.Fatalf("seed part: %v", err)
			}
			stats.Store(0)
			path, err := FetchGitHubRelease(ctx, opts)
			cancel()
			if !errors.Is(err, context.Canceled) || path != "" || stats.Load() != 0 {
				t.Errorf("%s: path %q, err %v, Lstat calls %d", tc.name, path, err,
					stats.Load())
			}
			assertUnchanged(t, old, payload)
			assertUnchanged(t, part, []byte("part"))
		}
	})
	t.Run("during download", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
			r *http.Request) {
			if r.URL.Path == "/asset" {
				cancel()
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			writeRelease(w, r, "asset.bin", "")
		}))
		t.Cleanup(srv.Close)
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		old := seedAsset(t, opts.DestDir, []byte("old"))
		path, err := FetchGitHubRelease(ctx, opts)
		check(t, path, err)
		assertUnchanged(t, old, []byte("old"))
	})
	t.Run("digest mismatch at the end of the body", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv, _ := lookupServer(t, payload, func(w http.ResponseWriter,
			r *http.Request) {
			writeRelease(w, r, "asset.bin", "sha256:"+strings.Repeat("0", 64))
		})
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		// Only the asset body cancels, after its last byte.
		hook := eofHookClient(srv, cancel).Transport
		opts.HTTPClient = &http.Client{Transport: testRoundTrip(
			func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/asset" {
					return hook.RoundTrip(r)
				}
				return srv.Client().Transport.RoundTrip(r)
			})}
		old := seedAsset(t, opts.DestDir, []byte("old"))
		path, err := FetchGitHubRelease(ctx, opts)
		if path != "" || errors.Is(err, context.Canceled) ||
			!strings.Contains(fmt.Sprint(err), "digest mismatch") {
			t.Errorf("path %q, err %v, want the digest mismatch as is", path, err)
		}
		assertUnchanged(t, old, []byte("old"))
	})
	t.Run("digest mismatch after a resume", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
			r *http.Request) {
			if r.URL.Path == "/asset" {
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(payload))
				return
			}
			writeRelease(w, r, "asset.bin", "sha256:"+strings.Repeat("0", 64))
		}))
		t.Cleanup(srv.Close)
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		// Only the asset body cancels, after its last byte.
		hook := eofHookClient(srv, cancel).Transport
		opts.HTTPClient = &http.Client{Transport: testRoundTrip(
			func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/asset" {
					return hook.RoundTrip(r)
				}
				return srv.Client().Transport.RoundTrip(r)
			})}
		old := seedAsset(t, opts.DestDir, []byte("old"))
		// A digest lets the call resume the partial file of an earlier run.
		part := filepath.Join(opts.DestDir, ".asset.bin.part")
		if err := os.WriteFile(part, payload[:4], 0o600); err != nil {
			t.Fatalf("seed part: %v", err)
		}
		path, err := FetchGitHubRelease(ctx, opts)
		if path != "" || !errors.Is(err, context.Canceled) ||
			!errors.Is(err, errDigestMismatch) {
			t.Errorf("path %q, err %v, want the cancellation and the digest mismatch",
				path, err)
		}
		assertUnchanged(t, old, []byte("old"))
		assertAbsent(t, part)
	})
	t.Run("after selection", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		body := `{"tag_name":"v1","assets":[{"name":"asset.bin","url":"",` +
			`"digest":"sha256:abc"}]}`
		h := &http.Client{Transport: testRoundTrip(func(r *http.Request) (*http.Response,
			error) {
			cancel()
			return &http.Response{StatusCode: http.StatusOK, Request: r,
				Header: http.Header{"Content-Type": {"application/json"}},
				Body:   io.NopCloser(strings.NewReader(body))}, nil
		})}
		dir := t.TempDir()
		old := seedAsset(t, dir, []byte("old"))
		path, err := FetchGitHubRelease(ctx, FetchOptions{
			Repo: "o/r", AssetName: "asset.bin", DestDir: dir, HTTPClient: h,
			FallbackToExisting: true, NoProgressBar: true, Stderr: io.Discard,
			BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
		})
		check(t, path, err)
		assertUnchanged(t, old, []byte("old"))
	})
	t.Run("notice writer", func(t *testing.T) {
		for _, skip := range []bool{true, false} {
			ctx, cancel := context.WithCancel(context.Background())
			srv, _ := lookupServer(t, payload, func(w http.ResponseWriter,
				r *http.Request) {
				if !skip {
					http.Error(w, "gone", http.StatusNotFound)
					return
				}
				writeRelease(w, r, "asset.bin", digest)
			})
			opts := lookupOptions(t, srv)
			opts.FallbackToExisting = true
			opts.Stdout = ghrelCancelWriter{cancel: cancel}
			opts.Stderr = ghrelCancelWriter{cancel: cancel}
			old := seedAsset(t, opts.DestDir, payload)
			path, err := FetchGitHubRelease(ctx, opts)
			check(t, path, err)
			assertUnchanged(t, old, payload)
			cancel()
		}
	})
}

// TestFetchGitHubReleaseStalePartial checks that without a digest to verify, a
// partial file of an earlier run is removed instead of resumed with Range.
func TestFetchGitHubReleaseStalePartial(t *testing.T) {
	payload := []byte("fresh payload")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	for _, skip := range []bool{false, true} {
		var ranges atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
			r *http.Request) {
			if r.URL.Path != "/asset" {
				if skip {
					writeRelease(w, r, "asset.bin", digest)
				} else {
					writeRelease(w, r, "asset.bin", "")
				}
				return
			}
			// Honor Range like GitHub does, so a resumed stale prefix would stay.
			var from int
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err == nil &&
				from < len(payload) {
				ranges.Add(1)
				w.Header().Set("Content-Range",
					fmt.Sprintf("bytes %d-%d/%d", from, len(payload)-1, len(payload)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[from:])
				return
			}
			_, _ = w.Write(payload)
		}))
		t.Cleanup(srv.Close)
		opts := lookupOptions(t, srv)
		opts.SkipVerify = skip
		part := filepath.Join(opts.DestDir, ".asset.bin.part")
		if err := os.WriteFile(part, []byte("STALE"), 0o644); err != nil {
			t.Fatalf("seed part: %v", err)
		}
		path, err := FetchGitHubRelease(context.Background(), opts)
		if err != nil || ranges.Load() != 0 {
			t.Fatalf("skip %v: path %q, err %v, range requests %d", skip, path, err,
				ranges.Load())
		}
		assertUnchanged(t, path, payload)
	}
	t.Run("digest keeps partial", func(t *testing.T) {
		var ranges atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
			r *http.Request) {
			if r.URL.Path != "/asset" {
				writeRelease(w, r, "asset.bin", digest)
				return
			}
			var from int
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err == nil &&
				from < len(payload) {
				ranges.Add(1)
				w.Header().Set("Content-Range",
					fmt.Sprintf("bytes %d-%d/%d", from, len(payload)-1, len(payload)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[from:])
				return
			}
			_, _ = w.Write(payload)
		}))
		t.Cleanup(srv.Close)
		opts := lookupOptions(t, srv)
		part := filepath.Join(opts.DestDir, ".asset.bin.part")
		if err := os.WriteFile(part, payload[:5], 0o644); err != nil {
			t.Fatalf("seed part: %v", err)
		}
		path, err := FetchGitHubRelease(context.Background(), opts)
		if err != nil || ranges.Load() != 1 {
			t.Fatalf("path %q, err %v, range requests %d", path, err, ranges.Load())
		}
		assertUnchanged(t, path, payload)
	})
	t.Run("removal fails", func(t *testing.T) {
		for _, fallback := range []bool{false, true} {
			srv, hits := assetServer(t, payload, func(w http.ResponseWriter,
				r *http.Request) {
				writeRelease(w, r, "asset.bin", "")
			})
			opts := lookupOptions(t, srv)
			opts.FallbackToExisting = fallback
			var log bytes.Buffer
			opts.Stderr = &log
			want := ""
			if fallback {
				want = seedAsset(t, opts.DestDir, []byte("old"))
			}
			part := filepath.Join(opts.DestDir, ".asset.bin.part")
			if err := os.MkdirAll(filepath.Join(part, "keep"), 0o755); err != nil {
				t.Fatalf("seed part dir: %v", err)
			}
			// The removal fails every attempt within the budget, before any request.
			path, err := FetchGitHubRelease(context.Background(), opts)
			failed := err != nil && strings.Contains(err.Error(), "remove partial file")
			if failed == fallback || path != want || hits.Load() != 0 ||
				strings.Count(log.String(), "failed: remove partial file") < 2 {
				t.Errorf("fallback %v: path %q, err %v, asset requests %d, log %q",
					fallback, path, err, hits.Load(), log.String())
			}
			if fallback {
				assertUnchanged(t, want, []byte("old"))
			}
		}
	})
}

// TestFetchGitHubReleaseWriteFailureUnderCancellation checks that FetchRelease keeps
// a write error that comes with a cancellation and does not fall back.
func TestFetchGitHubReleaseWriteFailureUnderCancellation(t *testing.T) {
	srv, hits := assetServer(t, []byte("unwritten"), func(w http.ResponseWriter,
		r *http.Request) {
		writeRelease(w, r, "asset.bin", "")
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wrapOpenPart(t, func(f *os.File) tempFile {
		return &cancelWriteFile{File: f, cancel: cancel}
	})
	opts := lookupOptions(t, srv)
	opts.FallbackToExisting = true
	seedAsset(t, opts.DestDir, []byte("old"))
	path, err := FetchGitHubRelease(ctx, opts)
	if path != "" || !errors.Is(err, context.Canceled) || !errors.Is(err, unix.ENOSPC) ||
		hits.Load() != 1 {
		t.Errorf("path %q, err %v, asset requests %d", path, err, hits.Load())
	}
}

// TestFetchGitHubReleaseNoticeWriteErrors checks that failing notice writers change
// the result of neither a skip nor a fallback.
func TestFetchGitHubReleaseNoticeWriteErrors(t *testing.T) {
	payload := []byte("cached")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	for _, skip := range []bool{true, false} {
		srv, _ := lookupServer(t, payload, func(w http.ResponseWriter, r *http.Request) {
			if !skip {
				http.Error(w, "gone", http.StatusNotFound)
				return
			}
			writeRelease(w, r, "asset.bin", digest)
		})
		opts := lookupOptions(t, srv)
		opts.FallbackToExisting = true
		opts.Stdout = ghrelFailWriter{}
		opts.Stderr = ghrelFailWriter{}
		old := seedAsset(t, opts.DestDir, payload)
		if path, err := FetchGitHubRelease(context.Background(), opts); err != nil ||
			path != old {
			t.Errorf("skip %v: path %q, err %v, want %q", skip, path, err, old)
		}
	}
}
