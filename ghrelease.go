// Package ci is documented in doc.go.
package ci

// cspell:ignore htmlurl commitish apihttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// releaseProgressBar allows tests to inspect the final upload error.
var releaseProgressBar = NewProgressBar

// Release is GitHub release metadata.
type Release struct {
	// ID is the repository-local release identifier.
	ID int64 `json:"id"`
	// TagName is the release's Git tag.
	TagName string `json:"tag_name"`
	// Name is the human-readable release title.
	Name string `json:"name"`
	// Body is the Markdown release description.
	Body string `json:"body"`
	// Draft indicates an unpublished release.
	Draft bool `json:"draft"`
	// Prerelease marks a release that GitHub labels as not production-ready.
	Prerelease bool `json:"prerelease"`
	// HTMLURL is the browser URL of the release.
	HTMLURL string `json:"html_url"`
	// UploadURL is the upload URI template returned by GitHub.
	UploadURL string `json:"upload_url"`
	// Assets contains the release's attached asset metadata.
	Assets []Asset `json:"assets"`
}

// Asset is GitHub release asset metadata.
type Asset struct {
	// ID is the repository-local asset identifier.
	ID int64 `json:"id"`
	// Name is the uploaded file name.
	Name string `json:"name"`
	// Size is the file size in bytes.
	Size int64 `json:"size"`
	// Digest is the GitHub content digest such as sha256:<hex>, empty when GitHub has
	// not computed it.
	Digest string `json:"digest"`
	// BrowserDownloadURL is GitHub's browser-facing asset URL.
	BrowserDownloadURL string `json:"browser_download_url"`
}

// GitHubAPIError represents an unsuccessful GitHub API response.
type GitHubAPIError struct {
	// StatusCode is the unsuccessful HTTP status.
	StatusCode int
	// Message contains the diagnostic response body.
	Message string
}

// Error returns the API status and diagnostic.
func (e *GitHubAPIError) Error() string {
	return fmt.Sprintf("GitHub API %d: %s", e.StatusCode, e.Message)
}

// GitHubClient publishes and downloads releases using net/http.
// A 429 or rate-limited 403 adds Retry-After (seconds or HTTP date) to backoff.
// An invalid value falls back to the reset time of an exhausted quota.
//
// Successful API GETs check the first next link before reading the body. An invalid
// next URL, credentials in it or a different origin from the request cause an error.
// Requests without a payload omit Content-Type.
type GitHubClient struct {
	repo, token, api, upload string
	http                     *http.Client
	backoff                  BackoffOptions
	noProgress               bool
	anonymous                bool
	stderr                   io.Writer
}

// GitHubOption configures NewGitHubClient.
type GitHubOption func(*GitHubClient)

// WithGitHubRepo sets owner/name. Both parts accept ASCII letters, digits, dots,
// underscores and hyphens, but neither can be empty, "." or "..".
func WithGitHubRepo(ownerName string) GitHubOption {
	return func(c *GitHubClient) { c.repo = ownerName }
}

// WithGitHubToken sets the API token. Surrounding whitespace is stripped; a blank
// token counts as missing. Invalid HTTP header values fail at construction.
func WithGitHubToken(token string) GitHubOption {
	return func(c *GitHubClient) { c.token = token }
}

// WithGitHubAnonymous allows an empty token; requests then carry no Authorization
// header, so only public repositories are readable. Changing releases and assets
// still needs a token and fails before any request without one.
func WithGitHubAnonymous(on bool) GitHubOption {
	return func(c *GitHubClient) { c.anonymous = on }
}

// WithGitHubAPIBaseURL overrides the REST endpoint.
func WithGitHubAPIBaseURL(u string) GitHubOption {
	return func(c *GitHubClient) { c.api = strings.TrimRight(u, "/") }
}

// WithGitHubUploadBaseURL overrides the asset upload endpoint.
func WithGitHubUploadBaseURL(u string) GitHubOption {
	return func(c *GitHubClient) { c.upload = strings.TrimRight(u, "/") }
}

// WithGitHubHTTPClient overrides the HTTP client.
func WithGitHubHTTPClient(h *http.Client) GitHubOption {
	return func(c *GitHubClient) { c.http = h }
}

// WithGitHubBackoff overrides the retry schedule.
func WithGitHubBackoff(b BackoffOptions) GitHubOption {
	return func(c *GitHubClient) { c.backoff = b }
}

// WithGitHubNoProgressBar disables upload and FetchRelease download progress.
func WithGitHubNoProgressBar(on bool) GitHubOption {
	return func(c *GitHubClient) { c.noProgress = on }
}

// WithGitHubStderr sets diagnostics and progress output.
func WithGitHubStderr(w io.Writer) GitHubOption {
	return func(c *GitHubClient) { c.stderr = w }
}

func validRepoPart(part string) bool {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	return validSegment(part) && strings.Trim(part, letters+"0123456789._-") == ""
}

func validReleaseTag(tag string) bool {
	for part := range strings.SplitSeq(tag, "/") {
		if !validSegment(part) {
			return false
		}
	}
	return true
}

// net/url accepts empty hosts and ports that the transport cannot dial.
func validGitHubURL(u *url.URL) bool {
	host := u.Hostname()
	if (u.Scheme != "http" && u.Scheme != "https") || host == "" || u.User != nil {
		return false
	}
	if strings.HasPrefix(u.Host, "[") || strings.Contains(host, ":") {
		if _, err := netip.ParseAddr(host); err != nil {
			return false
		}
	}
	if port := u.Port(); port != "" {
		_, err := strconv.ParseUint(port, 10, 16)
		return err == nil
	}
	return true
}

func validGitHubBase(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && validGitHubURL(u) && !strings.ContainsAny(raw, "?#")
}

// NewGitHubClient validates options without making any requests. The REST and upload
// bases must be HTTP(S) URLs with a host and no credentials, query or fragment.
// A path prefix is allowed.
func NewGitHubClient(opts ...GitHubOption) (*GitHubClient, error) {
	c := &GitHubClient{api: defaultAPIBaseURL, upload: "https://uploads.github.com",
		http: newAPIHTTPClient(), stderr: os.Stderr}
	for _, opt := range opts {
		opt(c)
	}
	if c.repo == "" {
		return nil, fmt.Errorf("NewGitHubClient: repo: %w", ErrMissingOption)
	}
	owner, name, _ := strings.Cut(c.repo, "/")
	if !validRepoPart(owner) || !validRepoPart(name) {
		return nil, fmt.Errorf("GitHub repository must be owner/name: %q", c.repo)
	}
	if !validGitHubBase(c.api) {
		return nil, errors.New("NewGitHubClient: invalid API base URL")
	}
	if !validGitHubBase(c.upload) {
		return nil, errors.New("NewGitHubClient: invalid upload base URL")
	}
	c.token = strings.TrimSpace(c.token)
	if !c.anonymous && c.token == "" {
		return nil, fmt.Errorf("NewGitHubClient: token: %w", ErrMissingOption)
	}
	for i := 0; i < len(c.token); i++ {
		if b := c.token[i]; b == 0x7f || (b < ' ' && b != '\t') {
			return nil, errors.New("NewGitHubClient: invalid token header value")
		}
	}
	if c.http == nil {
		c.http = newAPIHTTPClient()
	}
	if c.stderr == nil {
		c.stderr = os.Stderr
	}
	return c, nil
}

type releaseConfig struct {
	tag              string
	name             string
	body             string
	draft            bool
	target           string
	id               int64
	nameSet, bodySet bool
}

// ReleaseOption configures release operations.
type ReleaseOption func(*releaseConfig)

// WithReleaseTag sets a tag for lookup or creation. Each slash-separated part must
// be nonempty UTF-8 without control characters and cannot be "." or "..". The entire
// tag is escaped as one URL segment for published release lookups.
func WithReleaseTag(tag string) ReleaseOption {
	return func(c *releaseConfig) { c.tag = tag }
}

// WithReleaseName sets the release title; omission preserves an existing title.
func WithReleaseName(name string) ReleaseOption {
	return func(c *releaseConfig) { c.name, c.nameSet = name, true }
}

// WithReleaseBody sets Markdown release notes; omission preserves existing notes.
func WithReleaseBody(body string) ReleaseOption {
	return func(c *releaseConfig) { c.body, c.bodySet = body, true }
}

// WithReleaseDraft selects draft lookup and creation.
func WithReleaseDraft(draft bool) ReleaseOption {
	return func(c *releaseConfig) { c.draft = draft }
}

// WithReleaseTarget sets target_commitish on creation.
func WithReleaseTarget(commitish string) ReleaseOption {
	return func(c *releaseConfig) { c.target = commitish }
}

// WithReleaseID sets the required ID for deletion.
func WithReleaseID(id int64) ReleaseOption { return func(c *releaseConfig) { c.id = id } }
func releaseOptions(opts []ReleaseOption) *releaseConfig {
	c := &releaseConfig{}
	for _, opt := range opts {
		opt(c)
	}
	return c
}
func (c *GitHubClient) endpoint(suffix string) string {
	return c.api + "/repos/" + c.repo + "/releases" + suffix
}

func (c *GitHubClient) setHeaders(req *http.Request, accept string) {
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
}

// CheckRepository confirms that the repository exists and is readable with the client
// credentials. It checks status and next links but ignores the successful body.
// Any unsuccessful response, including 404 and 403, is an error.
func (c *GitHubClient) CheckRepository(ctx context.Context) error {
	_, err := c.request(ctx, http.MethodGet, c.api+"/repos/"+c.repo, nil, nil, "", 0)
	if err != nil {
		return fmt.Errorf("check GitHub repository %s: %w", c.repo, err)
	}
	return nil
}

// FindRelease finds a published release or the lowest-ID draft with the tag.
func (c *GitHubClient) FindRelease(ctx context.Context,
	opts ...ReleaseOption) (*Release, error) {
	r := releaseOptions(opts)
	if r.tag == "" {
		return nil, fmt.Errorf("FindRelease: tag: %w", ErrMissingOption)
	}
	if !validReleaseTag(r.tag) {
		return nil, errors.New("FindRelease: invalid tag")
	}
	if !r.draft {
		var rel Release
		_, err := c.request(ctx, http.MethodGet, c.endpoint("/tags/"+url.PathEscape(r.tag)),
			nil, &rel, "", 0)
		if isGitHubStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &rel, nil
	}
	var found *Release
	releases, err := getPages[Release](ctx, c, c.endpoint("?per_page=100"))
	if err != nil {
		return nil, err
	}
	for i := range releases {
		rel := &releases[i]
		if rel.Draft && rel.TagName == r.tag && (found == nil || rel.ID < found.ID) {
			found = rel
		}
	}
	return found, nil
}

// EnsureRelease creates or updates a release; it needs a token, checked before any
// request. Only explicitly set name and body that differ are sent, so an unchanged
// release costs the lookup alone, with no PATCH.
//
// Racing draft creators converge by deleting their newer duplicate, but only when the
// lookup after the creation already shows the other draft; otherwise both remain.
func (c *GitHubClient) EnsureRelease(ctx context.Context,
	opts ...ReleaseOption) (*Release, error) {
	if c.token == "" {
		return nil, fmt.Errorf("EnsureRelease: token: %w", ErrMissingOption)
	}
	r := releaseOptions(opts)
	rel, err := c.FindRelease(ctx, opts...)
	if err != nil {
		return nil, err
	}
	if rel != nil {
		return c.updateRelease(ctx, rel, r)
	}
	body := map[string]any{"tag_name": r.tag, "draft": r.draft}
	if r.nameSet {
		body["name"] = r.name
	}
	if r.bodySet {
		body["body"] = r.body
	}
	if r.target != "" {
		body["target_commitish"] = r.target
	}
	payload, _ := json.Marshal(body)
	var created Release
	_, err = c.request(ctx, http.MethodPost, c.endpoint(""), payload, &created, "", 0)
	if err != nil {
		var api *GitHubAPIError
		if !r.draft && errors.As(err, &api) && api.StatusCode == 422 &&
			strings.Contains(api.Message, "already_exists") {
			rel, findErr := c.FindRelease(ctx, opts...)
			if findErr != nil {
				return nil, findErr
			}
			if rel != nil {
				return c.updateRelease(ctx, rel, r)
			}
		}
		return nil, err
	}
	if r.draft {
		lowest, err := c.FindRelease(ctx, opts...)
		if err != nil {
			return nil, err
		}
		if lowest != nil && lowest.ID < created.ID {
			if err := c.DeleteRelease(ctx, WithReleaseID(created.ID)); err != nil {
				return nil, err
			}
			return c.updateRelease(ctx, lowest, r)
		}
	}
	return &created, nil
}
func (c *GitHubClient) updateRelease(ctx context.Context, rel *Release,
	r *releaseConfig) (*Release, error) {
	body := map[string]string{}
	if r.nameSet && rel.Name != r.name {
		body["name"] = r.name
	}
	if r.bodySet && rel.Body != r.body {
		body["body"] = r.body
	}
	if len(body) == 0 {
		return rel, nil
	}
	payload, _ := json.Marshal(body)
	var updated Release
	endpoint := c.endpoint("/" + strconv.FormatInt(rel.ID, 10))
	_, err := c.request(ctx, http.MethodPatch, endpoint, payload, &updated, "", 0)
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

type assetConfig struct {
	release, id int64
	path, name  string
	nameSet     bool
	replace     bool
}

// AssetOption configures asset operations.
type AssetOption func(*assetConfig)

// WithAssetRelease sets the required release ID for listing or uploading.
func WithAssetRelease(id int64) AssetOption {
	return func(c *assetConfig) { c.release = id }
}

// WithAssetPath sets the required upload file.
func WithAssetPath(path string) AssetOption {
	return func(c *assetConfig) { c.path = path }
}

// WithAssetName overrides the uploaded name, which defaults to the base name of the
// path. Either must be one nonempty UTF-8 path segment without control characters.
//
// "." and ".." fail, and so does an explicitly empty name, instead of falling back to
// the default.
func WithAssetName(name string) AssetOption {
	return func(c *assetConfig) { c.name, c.nameSet = name, true }
}

// WithAssetReplace deletes only assets with exactly the same name and retries
// duplicate-name conflicts.
//
// GitHub renames names with special characters, such as a space or a leading period,
// when it stores them; replacing such an asset needs WithAssetName with the stored
// name, or the upload ends with 422.
func WithAssetReplace(on bool) AssetOption {
	return func(c *assetConfig) { c.replace = on }
}

// WithAssetID sets the required asset ID for deletion.
func WithAssetID(id int64) AssetOption { return func(c *assetConfig) { c.id = id } }
func assetOptions(opts []AssetOption) *assetConfig {
	c := &assetConfig{}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// ListAssets follows Link pagination for a release's assets. Relative next links
// use the response URL after redirects but must stay on the original origin.
// Broken link entries are skipped; an invalid next URL fails the whole listing.
func (c *GitHubClient) ListAssets(ctx context.Context,
	opts ...AssetOption) ([]Asset, error) {
	a := assetOptions(opts)
	if a.release <= 0 {
		return nil, fmt.Errorf("ListAssets: release: %w", ErrMissingOption)
	}
	return getPages[Asset](ctx, c,
		c.endpoint("/"+strconv.FormatInt(a.release, 10)+"/assets?per_page=100"))
}

// getPages follows Link pagination and fails when a next URL repeats.
func getPages[T any](ctx context.Context, c *GitHubClient, next string) ([]T, error) {
	var items []T
	seen := map[string]bool{}
	for next != "" {
		if seen[next] {
			return nil, fmt.Errorf("GitHub pagination loop at %s", next)
		}
		seen[next] = true
		var page []T
		var err error
		next, err = c.request(ctx, http.MethodGet, next, nil, &page, "", 0)
		if err != nil {
			return nil, err
		}
		items = append(items, page...)
	}
	return items, nil
}

// UploadAsset uploads a file as a release asset and reports progress. It needs a
// token; the name and the file are checked before any request.
//
// The file must be a regular file, and a probe of its last reported byte must agree
// with its size. A FIFO fails, as does a virtual file with data behind a reported
// size of 0 or with less data than its size.
//
// A virtual file, as in /proc or /sys, that is really empty or matches its size is
// sent like any other.
//
// Every attempt reopens the file, which must stay a regular file at least as long as
// at the start; bytes after that size are not sent. A failure while the file is sent
// stops with an error naming the path.
//
// A rate limit, or a connection never made, repeats the upload with the full body.
// Other failures, 408 and 5xx stop, as does a connection broken once the body may be
// sent: GitHub may have the asset.
//
// Replacement deletes the matching assets first and allows at most three
// cleanup/upload cycles on duplicate names. A failed or canceled upload leaves the
// release without them; repeat the call.
func (c *GitHubClient) UploadAsset(ctx context.Context,
	opts ...AssetOption) (*Asset, error) {
	if c.token == "" {
		return nil, fmt.Errorf("UploadAsset: token: %w", ErrMissingOption)
	}
	a := assetOptions(opts)
	if a.release <= 0 {
		return nil, fmt.Errorf("UploadAsset: release: %w", ErrMissingOption)
	}
	if a.path == "" {
		return nil, fmt.Errorf("UploadAsset: path: %w", ErrMissingOption)
	}
	if !a.nameSet {
		a.name = filepath.Base(a.path)
	}
	if !validSegment(a.name) {
		return nil, fmt.Errorf("UploadAsset: invalid asset name %q", a.name)
	}
	f, size, err := openRegularFile(a.path)
	if err != nil {
		return nil, fmt.Errorf("UploadAsset: %w", err)
	}
	_ = f.Close()
	u := c.upload + "/repos/" + c.repo + "/releases/" + strconv.FormatInt(a.release, 10) +
		"/assets?name=" + url.QueryEscape(a.name)
	for range 3 {
		if a.replace {
			assets, err := c.ListAssets(ctx, WithAssetRelease(a.release))
			if err != nil {
				return nil, err
			}
			for _, asset := range assets {
				if asset.Name == a.name {
					if err := c.DeleteAsset(ctx, WithAssetID(asset.ID)); err != nil {
						return nil, err
					}
				}
			}
		}
		var asset Asset
		_, err = c.request(ctx, http.MethodPost, u, nil, &asset, a.path, size)
		if err == nil {
			return &asset, nil
		}
		var api *GitHubAPIError
		if !a.replace || !errors.As(err, &api) || api.StatusCode != 422 ||
			!strings.Contains(api.Message, "already_exists") {
			return nil, err
		}
	}
	return nil, err
}

// DeleteAsset deletes an asset; an already absent asset is not an error. It needs a
// token, checked before any request.
func (c *GitHubClient) DeleteAsset(ctx context.Context, opts ...AssetOption) error {
	if c.token == "" {
		return fmt.Errorf("DeleteAsset: token: %w", ErrMissingOption)
	}
	a := assetOptions(opts)
	if a.id <= 0 {
		return fmt.Errorf("DeleteAsset: id: %w", ErrMissingOption)
	}
	_, err := c.request(ctx, http.MethodDelete,
		c.endpoint("/assets/"+strconv.FormatInt(a.id, 10)), nil, nil, "", 0)
	if isGitHubStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// DeleteRelease deletes a release; an already absent release is not an error. It
// needs a token, checked before any request.
func (c *GitHubClient) DeleteRelease(ctx context.Context, opts ...ReleaseOption) error {
	if c.token == "" {
		return fmt.Errorf("DeleteRelease: token: %w", ErrMissingOption)
	}
	r := releaseOptions(opts)
	if r.id <= 0 {
		return fmt.Errorf("DeleteRelease: id: %w", ErrMissingOption)
	}
	_, err := c.request(ctx, http.MethodDelete,
		c.endpoint("/"+strconv.FormatInt(r.id, 10)), nil, nil, "", 0)
	if isGitHubStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}
func isGitHubStatus(err error, code int) bool {
	var api *GitHubAPIError
	return errors.As(err, &api) && api.StatusCode == code
}

// openUpload opens an upload file for one attempt and yields exactly size bytes; a
// file swapped for another type or cut shorter since the start fails.
func openUpload(file string, size int64) (io.ReadCloser, error) {
	f, length, err := openRegularFile(file)
	if err != nil {
		return nil, err
	}
	if length < size {
		_ = f.Close()
		return nil, fmt.Errorf("%s: shorter than %d bytes", file, size)
	}
	return &uploadBody{exactReader{file: f, left: size, path: file}, f}, nil
}

type uploadBody struct {
	exactReader
	io.Closer
}

func (c *GitHubClient) request(ctx context.Context, method, u string, payload []byte,
	out any, file string, size int64) (string, error) {
	var next string
	// POST is not idempotent, so a lost response must not trigger a duplicate.
	once := method == http.MethodPost
	err := Retry(ctx, RetryOptions{Name: "GitHub " + method, BackoffOptions: c.backoff,
		Stderr: c.stderr, IdleCloser: transportIdleCloser(c.http)},
		func(ctx context.Context) (err error) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
			if err != nil {
				return &stopRetry{fmt.Errorf("create GitHub request: %w", err)}
			}
			c.setHeaders(req, githubAcceptV3)
			if len(payload) > 0 {
				req.Header.Set("Content-Type", "application/json")
			}
			if file != "" {
				f, openErr := openUpload(file, size)
				if openErr != nil {
					return &stopRetry{fmt.Errorf("open asset: %w", openErr)}
				}
				defer func() { _ = f.Close() }()
				bar := releaseProgressBar(ctx, ProgressOptions{Name: filepath.Base(file),
					Total: size, Reverse: true, NoProgressBar: c.noProgress, Stderr: c.stderr})
				defer func() { bar.Finish(err) }()
				req.Body = bar.WrapReader(f)
				req.ContentLength = size
				// A redirect or a retry on a stale connection sends the body again; the
				// default GetBody would send the empty payload instead of the file.
				req.GetBody = func() (io.ReadCloser, error) {
					return openUpload(file, size)
				}
				if size == 0 {
					// Any other body of length 0 counts as unknown length and goes chunked.
					req.Body = http.NoBody
					req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
				}
				req.Header.Set("Content-Type", "application/octet-stream")
			}
			resp, err := c.http.Do(req)
			if err != nil {
				err = fmt.Errorf("GitHub request: %w", err)
				if once && !requestUnsent(err) {
					return &stopRetry{err}
				}
				return err
			}
			resp.Body = newStallBody(resp.Body, cancel)
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				body, err := errorBody(resp.Body)
				if err != nil {
					err = fmt.Errorf("read GitHub error: %w", err)
					if once {
						return &stopRetry{err}
					}
					return err
				}
				api := &GitHubAPIError{resp.StatusCode, body}
				if once && (resp.StatusCode >= 500 || resp.StatusCode == 408) {
					return &stopRetry{api}
				}
				limited, delay := githubRateLimit(resp.Header)
				if resp.StatusCode == 429 || (resp.StatusCode == 403 && limited) {
					return &retryPause{api, delay}
				}
				if resp.StatusCode >= 500 || resp.StatusCode == 408 {
					return api
				}
				return &stopRetry{api}
			}
			if method == http.MethodGet {
				base := req.URL
				if resp.Request != nil && resp.Request.URL != nil {
					base = resp.Request.URL
				}
				next, err = nextPage(resp.Header.Values("Link"), base, req.URL)
				if err != nil {
					return &stopRetry{err}
				}
			}
			if out != nil {
				if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
					err = fmt.Errorf("decode GitHub response: %w", err)
					if once {
						return &stopRetry{err}
					}
					return err
				}
			}
			return nil
		})
	return next, err
}

var githubNow = time.Now

// githubRateLimit reports a primary or secondary rate limit and the wait GitHub requests.
func githubRateLimit(h http.Header) (bool, time.Duration) {
	now := githubNow()
	if delay, ok := retryAfter(h.Get("Retry-After"), now); ok {
		return true, delay
	}
	if strings.Trim(h.Get("X-RateLimit-Remaining"), " \t") != "0" {
		return false, 0
	}
	reset, ok := decimalSeconds(strings.Trim(h.Get("X-RateLimit-Reset"), " \t"))
	if !ok {
		return true, 0
	}
	// Bound the timestamp before conversion: time.Unix itself may overflow.
	if reset > uint64(now.Add(math.MaxInt64).Unix()) {
		return true, math.MaxInt64
	}
	return true, max(0, time.Unix(int64(reset), 0).Sub(now))
}

const linkSpace = " \t\r\n\v\f"

func linkToken(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
		strings.IndexByte("!#$%&'*+-.^_`|~", b) >= 0
}

func linkQuoteEnd(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

// Only a leading angle bracket or a quote after a parameter name and its first
// equals sign can protect a separator. An unmatched opener must not hide a neighbor.
func linkParts(s string, sep byte) []string {
	const (
		start = iota
		param
		name
		afterName
		value
		other
	)
	var parts []string
	from, at := 0, start
	lastAngle := strings.LastIndexByte(s, '>')
	quotes := true
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case b == sep:
			parts = append(parts, s[from:i])
			from, at = i+1, start
		case b == ';':
			at = param
		case strings.IndexByte(linkSpace, b) >= 0:
			if at == name {
				at = afterName
			}
		case b == '<' && at == start && i < lastAngle:
			i += strings.IndexByte(s[i:], '>')
			at = other
		case b == '"' && at == value && quotes:
			if end := linkQuoteEnd(s[i:]); end >= 0 {
				i += end
			} else {
				// No more unescaped quotes: avoid scanning this suffix twice.
				quotes = false
			}
			at = other
		case at <= name && linkToken(b):
			at = name
		case (at == name || at == afterName) && b == '=':
			at = value
		default:
			at = other
		}
	}
	return append(parts, s[from:])
}

func linkValue(s string) (string, bool) {
	if !strings.HasPrefix(s, `"`) {
		for i := 0; i < len(s); i++ {
			if !linkToken(s[i]) {
				return "", false
			}
		}
		return s, true
	}
	if linkQuoteEnd(s) != len(s)-1 {
		return "", false
	}
	var text strings.Builder
	for i := 1; i < len(s)-1; i++ {
		if s[i] == '\\' {
			i++
		}
		text.WriteByte(s[i])
	}
	return text.String(), true
}

func nextTarget(item string) (string, bool) {
	item = strings.Trim(item, linkSpace)
	if !strings.HasPrefix(item, "<") || !utf8.ValidString(item) {
		return "", false
	}
	target, rest, ok := strings.Cut(item[1:], ">")
	rest = strings.Trim(rest, linkSpace)
	if !ok || !strings.HasPrefix(rest, ";") {
		return "", false
	}
	next := false
	for _, part := range linkParts(rest[1:], ';') {
		key, raw, assigned := strings.Cut(part, "=")
		key = strings.Trim(key, linkSpace)
		if assigned && key == "" {
			return "", false
		}
		for i := 0; i < len(key); i++ {
			if !linkToken(key[i]) {
				return "", false
			}
		}
		value, valid := linkValue(strings.Trim(raw, linkSpace))
		if !valid {
			return "", false
		}
		if asciiLower(key) == "rel" {
			for _, rel := range strings.FieldsFunc(value, func(r rune) bool {
				return strings.ContainsRune(linkSpace, r)
			}) {
				if asciiLower(rel) == "next" {
					next = true
				}
			}
		}
	}
	return target, next
}

func nextPage(links []string, base, origin *url.URL) (string, error) {
	for _, field := range links {
		for _, item := range linkParts(field, ',') {
			target, ok := nextTarget(item)
			if !ok {
				continue
			}
			u, err := base.Parse(target)
			if err != nil || !validGitHubURL(u) || !sameOrigin(origin, u) {
				return "", errors.New("invalid or cross-origin GitHub next page link")
			}
			// Parse leaves query escapes unchecked. Keep the original query intact.
			if _, err := url.QueryUnescape(u.RawQuery); err != nil {
				return "", errors.New("invalid query in GitHub next page link")
			}
			return u.String(), nil
		}
	}
	return "", nil
}
