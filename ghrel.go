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

	"golang.org/x/sys/unix"
)

// FetchOptions controls FetchGitHubRelease.
type FetchOptions struct {
	// Repo is "owner/name" of the GitHub repository.
	Repo string
	// Tag identifies the release. Empty means "latest". An invalid nonempty tag
	// fails before directory creation, even when FallbackToExisting is set.
	Tag string
	// AssetName is the exact asset file name to download. It must be a nonempty
	// valid UTF-8 path segment other than "." and "..", without backslashes or
	// control characters, otherwise it fails before any request.
	AssetName string
	// DestDir is the target directory, by default the working directory. A relative
	// one is joined to the working directory with symlinks resolved.
	//
	// The returned path keeps other symlinks, except before "..": as for the system,
	// ".." after a symlink leaves its target.
	DestDir string
	// FileMode is applied to the downloaded file. Defaults to 0o755.
	FileMode os.FileMode
	// Token is a GitHub token used for authentication. Required for private
	// repositories.
	Token string
	// SkipVerify ignores the asset digest returned by the API, even a malformed one:
	// the asset is always downloaded instead of reusing the local file, and the
	// download is not verified.
	//
	// FallbackToExisting may still keep the local file when the lookup or the
	// download fails.
	//
	// When false (the default), a digest must be empty or "sha256:" with 64 hex
	// digits in any case. An empty digest skips verification, any other form fails.
	SkipVerify bool
	// FallbackToExisting returns the existing regular file at DestDir/AssetName
	// when the release lookup or the download fails after all retries. Symlinks,
	// FIFOs and other special files are never kept.
	//
	// Cancellation, invalid options, a directory error, an invalid digest or asset
	// URL and a stale partial file that cannot be removed never fall back. A
	// failing notice write does not change the result.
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
	tagSet               bool
	mode                 os.FileMode
	skipVerify, fallback bool
	stallTimeout         time.Duration
	stallLimit           int64
	ciMode               *bool
	stdout               io.Writer
}

// WithFetchTag selects the release by tag, using the rules of WithReleaseTag.
// An explicit empty tag fails before any request, so an unset variable cannot
// fetch the latest release by accident; omit the option to select it.
func WithFetchTag(tag string) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.tag, c.tagSet = tag, true }
}

// WithFetchAsset sets the required exact asset file name to download.
func WithFetchAsset(name string) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.asset = name }
}

// WithFetchDestDir sets the target directory, by default the working directory.
// The returned path keeps symlinks, except before "..", as FetchOptions.DestDir.
func WithFetchDestDir(dir string) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.destDir = dir }
}

// WithFetchFileMode sets the mode applied to the downloaded file. Defaults to 0o755.
func WithFetchFileMode(mode os.FileMode) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.mode = mode }
}

// WithFetchSkipVerify ignores the API digest, even a malformed one: the asset is
// always downloaded instead of reusing the local file, and the download is not
// verified. The fallback of WithFetchFallback still applies.
func WithFetchSkipVerify(on bool) FetchReleaseOption {
	return func(c *fetchReleaseConfig) { c.skipVerify = on }
}

// WithFetchFallback returns the existing regular file at the destination when the
// release lookup or the download fails, with the limits of FallbackToExisting.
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
//
// An empty Tag selects the latest release. Asset names, digests, asset URLs, local
// files and cancellation follow the rules of FetchRelease.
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
		WithFetchAsset(opts.AssetName),
		WithFetchDestDir(opts.DestDir),
		WithFetchFileMode(opts.FileMode),
		WithFetchSkipVerify(opts.SkipVerify),
		WithFetchFallback(opts.FallbackToExisting),
		WithFetchStallTimeout(opts.StallTimeout),
		WithFetchStallLimit(opts.StallLimit),
		WithFetchStdout(opts.Stdout),
	}
	// WithFetchTag("") fails, but an empty Tag still means the latest release.
	if opts.Tag != "" {
		fetchOpts = append(fetchOpts, WithFetchTag(opts.Tag))
	}
	if opts.CIMode != nil {
		fetchOpts = append(fetchOpts, WithFetchCIMode(*opts.CIMode))
	}
	return c.FetchRelease(ctx, fetchOpts...)
}

// fetchMkdirAll creates the destination directory; tests replace it to cancel the
// context while the directory is being created.
var fetchMkdirAll = os.MkdirAll

// fetchRemove removes a stale partial file; tests replace it to make the removal
// fail.
var fetchRemove = os.Remove

// fetchLstat inspects local files; tests replace it to see which local steps run.
var fetchLstat = os.Lstat

// FetchRelease downloads the named asset of the release selected by WithFetchTag,
// or of the latest release, into the destination directory.
//
// It returns the absolute path; WithFetchDestDir tells how symlinks stay in it.
//
// The lookup goes through the client request with its response watchdog: 5xx and
// 408 answers are retried, 429 and rate-limited 403 wait for the server, other 4xx
// answers and a missing asset fail at once.
//
// The asset is downloaded like FetchURL, with resumable retries, the low-speed
// watchdog and sha256 verification when the API exposes a digest.
//
// The client token, backoff, progress setting and stderr serve both steps.
// Invalid asset names and tags, including an explicit empty tag, fail before
// directory creation and cannot trigger fallback.
//
// The asset URL must stay on the API origin without credentials, because the first
// asset request carries the token. A digest that is neither empty nor "sha256:" with
// 64 hex digits fails unless verification is skipped.
//
// Only a regular file at the destination is reused or kept as a fallback, and its
// mode stays as it is.
//
// A canceled context never reuses or keeps such a file, but a download whose body
// was already read may still complete and stay in place.
//
// Without a digest to verify, a partial file left by an earlier run is removed
// instead of resumed.
//
// Retries within one call still resume their own partial file, and without a
// digest nothing shows that the asset did not change between them.
func (c *GitHubClient) FetchRelease(ctx context.Context,
	opts ...FetchReleaseOption) (string, error) {
	f := &fetchReleaseConfig{}
	for _, opt := range opts {
		opt(f)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if f.asset == "" {
		return "", fmt.Errorf("FetchRelease: asset: %w", ErrMissingOption)
	}
	// A backslash separates paths on Windows and is no valid GitHub asset name.
	if !validSegment(f.asset) || strings.ContainsRune(f.asset, '\\') {
		return "", errors.New("FetchRelease: invalid asset name")
	}
	if f.tagSet && !validReleaseTag(f.tag) {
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
	if !filepath.IsAbs(destDir) {
		// The kernel reports the working directory with symlinks resolved, as Rust's
		// current_dir does; os.Getwd may return the logical $PWD instead.
		wd, err := unix.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		// Unlike filepath.Join, concatenation keeps ".." for MkdirAll and the system.
		destDir = wd + string(filepath.Separator) + destDir
	}
	dirErr := fetchMkdirAll(destDir, 0o755)
	if dirErr != nil {
		dirErr = fmt.Errorf("mkdir %s: %w", destDir, dirErr)
	} else if ctx.Err() == nil {
		destDir, dirErr = resolveDotDot(destDir)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if dirErr != nil {
		return "", dirErr
	}
	dest := filepath.Join(destDir, f.asset)
	asset, err := c.releaseAsset(ctx, f.tag, f.asset)
	if err != nil {
		return f.keepExisting(ctx, dl.Stderr, dest, "API unavailable", err)
	}
	var want string
	var digestErr error
	if !f.skipVerify {
		want, digestErr = parseDigest(asset.Digest)
	}
	reuse := false
	var staleErr error
	switch {
	case ctx.Err() != nil:
		// A context canceled with the answer starts no local step.
	case want != "":
		// A context canceled during Lstat skips hashing a possibly large file; a
		// read error only means that it cannot be reused.
		if localAsset(dest) && ctx.Err() == nil {
			local, err := sha256File(dest)
			reuse = err == nil && local == want
		}
	case digestErr == nil:
		// Only a digest shows that a partial file of an earlier run belongs to the
		// same asset; resuming it unchecked could join two different files. A
		// missing one is left alone: a read-only directory refuses even that removal.
		part := partPath(&dl, dest)
		_, err := fetchLstat(part)
		switch {
		case err == nil && ctx.Err() == nil:
			staleErr = fetchRemove(part)
		case err != nil && !errors.Is(err, os.ErrNotExist):
			// A partial file that cannot be inspected might still be resumed.
			staleErr = err
		}
	}
	// A cancellation that arrived with the answer or during a local step beats
	// errors in the metadata, a failed removal and the reuse of the local file.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if digestErr != nil {
		return "", digestErr
	}
	if reuse {
		fmt.Fprintf(dl.Stdout, "==> %s: up to date, skipping download\n", f.asset)
		return f.done(ctx, dest)
	}
	if asset.URL == "" {
		return "", errors.New("empty asset URL in release payload")
	}
	if !c.onAPIOrigin(asset.URL) {
		return "", errors.New(
			"FetchRelease: asset URL must be on the API origin without credentials")
	}
	if staleErr != nil && !errors.Is(staleErr, os.ErrNotExist) {
		return "", fmt.Errorf("stale partial file: %w", staleErr)
	}
	dl.WantDigest = want
	if err := downloadWithRetry(ctx, &dl, asset.URL, dest); err != nil {
		return f.keepExisting(ctx, dl.Stderr, dest, "download failed", err)
	}
	return dest, nil
}

// keepExisting returns the existing regular file after a final lookup or download
// error when fallback is on. A canceled context never falls back: the caller asked
// to stop, not to keep an old binary.
func (f *fetchReleaseConfig) keepExisting(ctx context.Context, w io.Writer, dest,
	what string, err error) (string, error) {
	// A canceled context starts no Lstat; one canceled during it is checked below.
	keep := false
	if ctx.Err() == nil {
		keep = f.fallback && localAsset(dest)
	}
	if cause := ctx.Err(); cause != nil {
		// An error that already reports the cancellation keeps its context and the
		// last error Retry attached, if any; any other one is attached to it.
		if !errors.Is(err, cause) {
			err = retryCanceled(cause, err, nil)
		}
		return "", err
	}
	if !keep {
		return "", err
	}
	fmt.Fprintf(w, "==> %s: %s, using existing binary\n", f.asset, what)
	return f.done(ctx, dest)
}

// done lets a cancellation from a notice writer win over a local success. Write
// errors themselves are ignored: they do not make the file unusable.
func (f *fetchReleaseConfig) done(ctx context.Context, dest string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return dest, nil
}

// resolveDotDot resolves symlinks in the absolute dir only up to its last "..",
// and later symlinks stay in the path.
//
// The system applies ".." to the target of a symlink, while filepath.Join and the
// download helpers drop both lexically.
func resolveDotDot(dir string) (string, error) {
	elems := strings.Split(dir, string(filepath.Separator))
	last := -1
	for i, elem := range elems {
		if elem == ".." {
			last = i
		}
	}
	if last < 0 {
		return filepath.Clean(dir), nil
	}
	head := strings.Join(elems[:last+1], string(filepath.Separator))
	resolved, err := filepath.EvalSymlinks(head)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", head, err)
	}
	return filepath.Join(append([]string{resolved}, elems[last+1:]...)...), nil
}

// localAsset accepts only a regular file at path itself. A final symlink or a
// special file is neither reused nor kept, and hashing a FIFO would block.
func localAsset(path string) bool {
	info, err := fetchLstat(path)
	return err == nil && info.Mode().IsRegular()
}

// onAPIOrigin keeps the token on the configured API: the first asset request
// carries it, and only redirects to other origins drop it.
func (c *GitHubClient) onAPIOrigin(raw string) bool {
	u, err := url.Parse(raw)
	api, apiErr := url.Parse(c.api)
	return err == nil && apiErr == nil && validGitHubURL(u) && sameOrigin(u, api)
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

// parseDigest returns the lowercase hex of a "sha256:<64 hex>" digest. An empty
// digest, as on assets uploaded before GitHub computed one, gives "" and no
// verification; any other form fails instead of silently disabling it.
func parseDigest(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	sum, ok := strings.CutPrefix(raw, "sha256:")
	if !ok || len(sum) != 64 || strings.Trim(sum, "0123456789abcdefABCDEF") != "" {
		return "", fmt.Errorf("FetchRelease: unsupported asset digest %q", raw)
	}
	return strings.ToLower(sum), nil
}

func tagLabel(tag string) string {
	if tag == "" {
		return "latest"
	}
	return tag
}
