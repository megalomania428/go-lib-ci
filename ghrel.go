// Package ci is documented in doc.go.
package ci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FetchOptions controls FetchGitHubRelease.
type FetchOptions struct {
	// Repo is "owner/name" of the GitHub repository.
	Repo string
	// Tag identifies the release. Empty means "latest". An invalid nonempty tag
	// fails before directory creation, even when FallbackToExisting is set.
	Tag string
	// AssetName is the exact asset file name to download.
	AssetName string
	// DestDir is the target directory. The final path is DestDir/AssetName.
	// When empty, the current working directory is used.
	DestDir string
	// FileMode is applied to the downloaded file. Defaults to 0o755.
	FileMode os.FileMode
	// Token is a GitHub token used for authentication. Required for private
	// repositories.
	Token string
	// SkipVerify disables sha256 verification against the asset .digest
	// field returned by the API. When false (the default) and the API
	// exposes a digest, the downloaded file is verified and a mismatch
	// causes an error.
	SkipVerify bool
	// FallbackToExisting returns the existing file at DestDir/AssetName when
	// either the API request or the download fails after all retries.
	FallbackToExisting bool
	// ConnectTimeout limits the TCP connect, TLS handshake and response. Zero
	// keeps the default of 11 seconds.
	ConnectTimeout time.Duration
	// StallTimeout aborts the transfer if less than StallLimit bytes have
	// been received during that window. Zero keeps the default of 30
	// seconds. Set to a negative value to disable the watchdog.
	StallTimeout time.Duration
	// StallLimit is the minimum acceptable throughput in bytes per
	// StallTimeout window. Zero keeps the default of 1 byte.
	StallLimit int64
	// BackoffOptions carries the retry/backoff schedule knobs shared with
	// DownloadOptions and RetryOptions.
	BackoffOptions
	// HTTPClient overrides the default *http.Client.
	HTTPClient *http.Client
	// APIBaseURL overrides the GitHub API endpoint. Defaults to
	// https://api.github.com.
	APIBaseURL string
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
	defaultAPIBaseURL = "https://api.github.com"
	githubAcceptV3    = "application/vnd.github+json"
	githubAPIVersion  = "2022-11-28"
)

type ghAsset struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Digest string `json:"digest"`
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

// FetchReleaseOption configures (*GitHubClient).FetchRelease.
type FetchReleaseOption func(*fetchReleaseConfig)

type fetchReleaseConfig struct {
	tag, asset, destDir  string
	mode                 os.FileMode
	skipVerify, fallback bool
	stallTimeout         time.Duration
	stallLimit           int64
	ciMode               *bool
	stdout               io.Writer
}

// WithFetchTag selects the release by tag, using the rules of WithReleaseTag.
// An empty tag selects the latest release.
func WithFetchTag(tag string) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.tag = tag }
}

// WithFetchAsset sets the required exact asset file name to download.
func WithFetchAsset(name string) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.asset = name }
}

// WithFetchDestDir sets the target directory. The final path is dir/asset. When
// empty, the current working directory is used.
func WithFetchDestDir(dir string) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.destDir = dir }
}

// WithFetchFileMode sets the mode applied to the downloaded file. Defaults to 0o755.
func WithFetchFileMode(mode os.FileMode) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.mode = mode }
}

// WithFetchSkipVerify skips reusing a local file whose sha256 matches the API
// digest. The download itself is still verified against that digest.
func WithFetchSkipVerify(on bool) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.skipVerify = on }
}

// WithFetchFallback returns the existing file at the destination when the release
// lookup or the download fails.
func WithFetchFallback(on bool) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.fallback = on }
}

// WithFetchStallTimeout sets the asset download watchdog window. Zero keeps the
// default of 30 seconds and a negative value disables it.
//
// The release lookup keeps the client response watchdog.
func WithFetchStallTimeout(d time.Duration) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.stallTimeout = d }
}

// WithFetchStallLimit sets the minimum bytes per stall window. Zero keeps the
// default of 1 byte.
func WithFetchStallLimit(n int64) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.stallLimit = n }
}

// WithFetchCIMode forces (true) or suppresses (false) the curl-like non-TTY
// progress renderer instead of picking it from the terminal.
func WithFetchCIMode(on bool) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.ciMode = &on }
}

// WithFetchStdout sets the informational output. Defaults to os.Stdout.
func WithFetchStdout(w io.Writer) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.stdout = w }
}

// FetchGitHubRelease downloads a single named asset from a GitHub release.
// It returns the absolute path to the local file. Retries, low-speed watchdog
// and sha256 verification (when the API exposes it) are applied automatically.
// The AssetName must match exactly; no substitutions are performed. An HTTP
// error status gives an error that quotes up to 8192 bytes of the response body.
//
// It wraps (*GitHubClient).FetchRelease. NewGitHubClient checks Repo and any
// nonempty APIBaseURL and trims Token; a blank token reads public releases
// anonymously. A nil HTTPClient is built from ConnectTimeout.
//
// The release lookup follows the client: 5xx and 408 answers are retried, while
// other 4xx answers and a missing asset fail at once. The tag is escaped as one
// path segment.
//
// Answers 429 and rate-limited 403 are retried after Retry-After or the limit
// reset on top of the backoff.
//
// The lookup response body keeps the client watchdog whatever StallTimeout is.
func FetchGitHubRelease(ctx context.Context, opts FetchOptions) (string, error) {
	// applyDownloadDefaults builds the default *http.Client from ConnectTimeout,
	// so the lookup and the asset download share it.
	dl := DownloadOptions{ConnectTimeout: opts.ConnectTimeout,
		HTTPClient: opts.HTTPClient}
	applyDownloadDefaults(&dl)
	clientOpts := []GitHubOption{
		WithGitHubRepo(opts.Repo),
		WithGitHubToken(opts.Token),
		// An empty Token reads public releases.
		WithGitHubAnonymous(true),
		WithGitHubHTTPClient(dl.HTTPClient),
		WithGitHubBackoff(opts.BackoffOptions),
		WithGitHubNoProgressBar(opts.NoProgressBar),
		WithGitHubStderr(opts.Stderr),
	}
	// WithGitHubAPIBaseURL("") would clear the default endpoint.
	if opts.APIBaseURL != "" {
		clientOpts = append(clientOpts, WithGitHubAPIBaseURL(opts.APIBaseURL))
	}
	c, err := NewGitHubClient(clientOpts...)
	if err != nil {
		return "", err
	}
	fetchOpts := []FetchReleaseOption{
		WithFetchTag(opts.Tag),
		WithFetchAsset(opts.AssetName),
		WithFetchDestDir(opts.DestDir),
		WithFetchFileMode(opts.FileMode),
		WithFetchSkipVerify(opts.SkipVerify),
		WithFetchFallback(opts.FallbackToExisting),
		WithFetchStallTimeout(opts.StallTimeout),
		WithFetchStallLimit(opts.StallLimit),
		WithFetchStdout(opts.Stdout),
	}
	if opts.CIMode != nil {
		fetchOpts = append(fetchOpts, WithFetchCIMode(*opts.CIMode))
	}
	return c.FetchRelease(ctx, fetchOpts...)
}

// FetchRelease downloads the named asset of the release selected by WithFetchTag,
// or of the latest release, into the destination directory and returns the path.
//
// The lookup goes through the client request with its response watchdog: 5xx and
// 408 answers are retried, 429 and rate-limited 403 wait for the server, other 4xx
// answers and a missing asset fail at once.
//
// The asset is downloaded like FetchURL, with resumable retries, the low-speed
// watchdog and sha256 verification when the API exposes a digest.
//
// The client token, backoff, progress setting and stderr serve both steps.
// Invalid tags fail before directory creation and cannot trigger fallback.
func (c *GitHubClient) FetchRelease(ctx context.Context,
	opts ...FetchReleaseOption) (string, error) {
	f := &fetchReleaseConfig{}
	for _, opt := range opts {
		opt(f)
	}
	if f.asset == "" {
		return "", fmt.Errorf("FetchRelease: asset: %w", ErrMissingOption)
	}
	if f.tag != "" && !validReleaseTag(f.tag) {
		return "", errors.New("FetchRelease: invalid tag")
	}
	dl := DownloadOptions{
		Name:     f.asset,
		FileMode: f.mode,
		SetHeaders: func(req *http.Request) {
			c.setHeaders(req, "application/octet-stream")
		},
		StallTimeout:   f.stallTimeout,
		StallLimit:     f.stallLimit,
		BackoffOptions: c.backoff,
		HTTPClient:     c.http,
		NoProgressBar:  c.noProgress,
		CIMode:         f.ciMode,
		Stdout:         f.stdout,
		Stderr:         c.stderr,
	}
	applyDownloadDefaults(&dl)
	destDir := f.destDir
	if destDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		destDir = wd
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", destDir, err)
	}
	dest := filepath.Join(destDir, f.asset)
	asset, err := c.releaseAsset(ctx, f.tag, f.asset)
	if err != nil {
		if f.fallback && fileExists(dest) {
			fmt.Fprintf(
				dl.Stderr, "==> %s: API unavailable, using existing binary\n",
				f.asset,
			)
			return dest, nil
		}
		return "", err
	}
	remoteDigest := parseDigest(asset.Digest)
	if !f.skipVerify && remoteDigest != "" {
		if fileExists(dest) {
			local, err := sha256File(dest)
			if err == nil && local == remoteDigest {
				fmt.Fprintf(
					dl.Stdout, "==> %s: up to date, skipping download\n",
					f.asset,
				)
				return dest, nil
			}
		}
	}
	if asset.URL == "" {
		return "", errors.New("empty asset URL in release payload")
	}
	dl.WantDigest = remoteDigest
	if err := downloadWithRetry(ctx, &dl, asset.URL, dest); err != nil {
		if f.fallback && fileExists(dest) {
			fmt.Fprintf(
				dl.Stderr, "==> %s: download failed, using existing binary\n",
				f.asset,
			)
			return dest, nil
		}
		return "", err
	}
	return dest, nil
}

// releaseAsset finds the named asset of the tagged release, or of the latest one
// when tag is empty. Errors start with "fetch release metadata", which callers of
// FetchGitHubRelease match.
func (c *GitHubClient) releaseAsset(ctx context.Context, tag, name string) (*ghAsset,
	error) {
	u := c.endpoint("/latest")
	if tag != "" {
		u = c.endpoint("/tags/" + url.PathEscape(tag))
	}
	var rel ghRelease
	if _, err := c.request(ctx, http.MethodGet, u, nil, &rel, "", 0); err != nil {
		return nil, fmt.Errorf("fetch release metadata: %w", err)
	}
	for i := range rel.Assets {
		if rel.Assets[i].Name == name {
			return &rel.Assets[i], nil
		}
	}
	return nil, fmt.Errorf(
		"fetch release metadata: asset %q not found in release %s of %s",
		name, tagLabel(tag), c.repo,
	)
}

func parseDigest(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "sha256:") {
		return strings.TrimPrefix(raw, "sha256:")
	}
	return ""
}

func tagLabel(tag string) string {
	if tag == "" {
		return "latest"
	}
	return tag
}
