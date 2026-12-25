// Package ci is documented in doc.go.
// cspell:ignore hashicorp cleanhttp retryablehttp mapstructure hcl kubernetes apihttp
package ci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// defaultVaultTimeout bounds one attempt of ReadVaultKVv2 when HTTPTimeout is not set.
const defaultVaultTimeout = 30 * time.Second

// vaultNow reads the clock for an HTTP date in Retry-After; tests fix it.
var vaultNow = time.Now

// VaultClient reads secrets from a KV v2 mount over the Vault HTTP API.
type VaultClient struct {
	baseURL    *url.URL
	token      string
	httpClient *http.Client
	backoff    BackoffOptions
	stderr     io.Writer
}

// VaultOptions configures a VaultClient.
type VaultOptions struct {
	// Address is the Vault base URL, e.g. http://vault.example.com:8200. A path
	// prefix, such as that of a reverse proxy, stays in front of /v1.
	//
	// The URL must be HTTP(S) with a host and a valid port, without user info, query
	// or fragment, and without white space, control characters or backslashes.
	Address string
	// Token is the Vault token sent as "Authorization: Bearer <token>". The default
	// client drops it on a redirect to another origin, while a custom HTTPClient
	// follows its own CheckRedirect. Surrounding white space is trimmed.
	Token string
	// HTTPTimeout bounds one attempt, including the response body, and defaults to
	// 30s when zero or negative. The default client also gives up on response
	// headers after 11s, like the other API clients. Ignored when HTTPClient is set.
	HTTPTimeout time.Duration
	// HTTPClient overrides the default *http.Client, e.g. to trust a private CA or to
	// use a test server's client. ReadVaultKVv2 retries on top of it, so its transport
	// must neither retry nor turn statuses into errors.
	HTTPClient *http.Client
	// BackoffOptions schedules the retries of ReadVaultKVv2; a negative MaxRetriesTime
	// disables them.
	BackoffOptions
	// Stderr receives retry warnings. Defaults to os.Stderr.
	Stderr io.Writer
}

// NewVaultClient validates the options and returns a ready-to-use VaultClient.
// Errors about the address do not quote it, because it may carry a password.
func NewVaultClient(opts VaultOptions) (*VaultClient, error) {
	if opts.Address == "" {
		return nil, errors.New("vault address is required")
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		return nil, errors.New("vault token is required")
	}
	if !validHeaderValue(token) {
		return nil, errors.New("vault token is not a valid header value")
	}
	// Every API base follows one rule: HTTP(S), an explicit host and no credentials,
	// query or fragment.
	if !validBaseURL(opts.Address) {
		return nil, errors.New(
			"vault address must be an HTTP(S) URL with a host and no credentials, " +
				"query or fragment")
	}
	parsed, _ := url.Parse(opts.Address)
	httpClient := opts.HTTPClient
	if httpClient == nil {
		timeout := opts.HTTPTimeout
		if timeout <= 0 {
			timeout = defaultVaultTimeout
		}
		httpClient = newAPIHTTPClient()
		httpClient.Timeout = timeout
	}
	return &VaultClient{
		baseURL:    parsed,
		token:      token,
		httpClient: httpClient,
		backoff:    opts.BackoffOptions,
		stderr:     opts.Stderr,
	}, nil
}

// VaultSecretRef points at a single value inside a KV v2 secret. Path is the
// storage path without the mount and without the "/data/" prefix, Key is
// the map key inside the secret. Mount is a single path segment, so a nested
// mount such as "team/kv" is rejected by ReadVaultKVv2.
type VaultSecretRef struct {
	Mount string
	Path  string
	Key   string
}

// ParseVaultKVv2Path splits a slash-separated string of the form
// "<mount>/<path>/<key>" into a VaultSecretRef suitable for KV v2 lookups: the
// last segment becomes the key, everything up to the last "/" becomes the
// storage path, and the very first segment is treated as the mount name.
// A minimum of two segments (mount + key) is required.
//
// The mount and the path segments must not be "." or "..", contain control
// characters or invalid UTF-8; the error quotes the whole raw string.
func ParseVaultKVv2Path(raw string) (VaultSecretRef, error) {
	trimmed := strings.Trim(raw, "/")
	if trimmed == "" {
		return VaultSecretRef{}, fmt.Errorf("secret path %q is empty", raw)
	}
	segments := strings.Split(trimmed, "/")
	for _, seg := range segments {
		if seg == "" {
			return VaultSecretRef{}, fmt.Errorf(
				"secret path %q contains empty segment", raw,
			)
		}
	}
	if len(segments) < 2 {
		return VaultSecretRef{}, fmt.Errorf(
			"secret path %q must contain at least <mount>/<key>", raw,
		)
	}
	ref := VaultSecretRef{
		Mount: segments[0],
		Key:   segments[len(segments)-1],
	}
	if len(segments) > 2 {
		ref.Path = strings.Join(segments[1:len(segments)-1], "/")
	}
	if err := checkVaultSecretRef(ref); err != nil {
		return VaultSecretRef{}, fmt.Errorf("secret path %q: %w", raw, err)
	}
	return ref, nil
}

// ReadVaultKVv2 reads the value stored under ref.Key inside the KV v2 secret
// at <mount>/data/<path>. It returns the raw string value and an error when
// the request fails, the secret does not exist or the key is missing.
//
// A reference built by hand is checked as in ParseVaultKVv2Path, and Key must not
// be empty; an invalid one sends nothing. A secret without a data.data object, as
// on a KV v1 mount, is an error of its own.
//
// Network failures, a broken body of a successful answer, invalid JSON and the
// statuses 408, 429 and 500-599 are retried, waiting Retry-After on top of the
// backoff. Other statuses end the read at once, even if their body breaks.
//
// A 404 reports the secret as not found. The error of another failed status names
// the status and the secret path, not the URL, and keeps at most 8192 bytes of the
// body; if that body breaks, the error is the read failure.
func (c *VaultClient) ReadVaultKVv2(ctx context.Context, ref VaultSecretRef) (string,
	error) {
	if err := checkVaultSecretRef(ref); err != nil {
		return "", fmt.Errorf("invalid vault secret: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		vaultEndpoint(c.baseURL, ref), nil)
	if err != nil {
		return "", fmt.Errorf("build vault request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	var doc any
	err = Retry(ctx, RetryOptions{Name: "vault read " + vaultSecretPath(ref),
		BackoffOptions: c.backoff, Stderr: c.stderr,
		IdleCloser: transportIdleCloser(c.httpClient)},
		func(ctx context.Context) (err error) {
			doc, err = c.attempt(ctx, req, ref)
			return err
		})
	if err != nil {
		return "", err
	}
	return vaultValue(doc, ref)
}

// attempt sends one request and decodes the JSON of a successful answer.
func (c *VaultClient) attempt(ctx context.Context, req *http.Request,
	ref VaultSecretRef) (any, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := c.httpClient.Do(req.Clone(ctx))
	if err != nil {
		return nil, fmt.Errorf("vault request: %w", err)
	}
	resp.Body = newStallBody(resp.Body, cancel)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		err = fmt.Errorf("vault secret %s not found", vaultSecretPath(ref))
		return nil, &stopRetry{err}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, vaultRejected(resp, ref)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read vault response: %w", err)
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode vault response: %w", err)
	}
	return doc, nil
}

// vaultRejected lets the status alone decide on a retry, even if its body breaks.
// Retry-After is read before the body, and an HTTP date counts from its end.
func vaultRejected(resp *http.Response, ref VaultSecretRef) error {
	code := resp.StatusCode
	retried := code == http.StatusRequestTimeout || code == http.StatusTooManyRequests ||
		(code >= 500 && code <= 599)
	header := resp.Header.Get("Retry-After")
	text, err := errorBody(resp.Body)
	if err != nil {
		err = fmt.Errorf("read vault error: %w", err)
	} else {
		err = fmt.Errorf("vault returned %d for %s: %s", code, vaultSecretPath(ref), text)
	}
	if !retried {
		return &stopRetry{err}
	}
	delay, _ := retryAfter(header, vaultNow())
	return &retryPause{err, delay}
}

// vaultValue tells a missing data.data object, as on a KV v1 mount, from a missing
// key.
func vaultValue(doc any, ref VaultSecretRef) (string, error) {
	envelope, _ := doc.(map[string]any)
	data, _ := envelope["data"].(map[string]any)
	values, ok := data["data"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("vault secret %s has no data", vaultSecretPath(ref))
	}
	raw, ok := values[ref.Key]
	if !ok {
		return "", fmt.Errorf(
			"vault secret %s has no key %q", vaultSecretPath(ref), ref.Key,
		)
	}
	value, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf(
			"vault secret %s key %q is %T, want string",
			vaultSecretPath(ref), ref.Key, raw,
		)
	}
	if value == "" {
		return "", fmt.Errorf(
			"vault secret %s key %q is empty",
			vaultSecretPath(ref), ref.Key,
		)
	}
	return value, nil
}

// checkVaultSecretRef keeps the request inside the mount: a ".." segment would
// lead the same token to another API path. The key is a JSON field, not a part
// of the URL, so it only needs to be non-empty.
func checkVaultSecretRef(ref VaultSecretRef) error {
	if !validSegment(ref.Mount) {
		return fmt.Errorf("bad mount %q", ref.Mount)
	}
	if ref.Path != "" {
		for _, seg := range strings.Split(ref.Path, "/") {
			if !validSegment(seg) {
				return fmt.Errorf("bad path %q", ref.Path)
			}
		}
	}
	if ref.Key == "" {
		return errors.New("empty key")
	}
	return nil
}

// vaultSecretPath renders ref as a human-readable "<mount>/<path>" string for
// error messages, omitting the trailing slash when ref.Path is empty.
func vaultSecretPath(ref VaultSecretRef) string {
	if ref.Path == "" {
		return ref.Mount
	}
	return ref.Mount + "/" + ref.Path
}

// vaultEndpoint appends the KV v2 read path to the path of the address and
// escapes every segment, so "?" or "%" in a name stay part of it.
func vaultEndpoint(base *url.URL, ref VaultSecretRef) string {
	segments := []string{"v1", ref.Mount, "data"}
	if ref.Path != "" {
		segments = append(segments, strings.Split(ref.Path, "/")...)
	}
	raw := base.RawPath
	if raw == "" {
		raw = base.EscapedPath()
	}
	u := *base
	u.Path, u.RawPath = base.Path, escapeRawPath(raw)
	// An escaped final slash, as in "/proxy%2F", is a part of the prefix.
	if strings.HasSuffix(u.RawPath, "/") {
		u.Path = strings.TrimSuffix(u.Path, "/")
		u.RawPath = strings.TrimSuffix(u.RawPath, "/")
	}
	for _, seg := range segments {
		u.Path += "/" + seg
		u.RawPath += "/" + url.PathEscape(seg)
	}
	return u.String()
}

// escapeRawPath percent-encodes the bytes that url.URL refuses to keep in RawPath,
// such as raw UTF-8, so an escaped "/" of the address survives in the request.
func escapeRawPath(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i : i+1]
		if strings.IndexByte("%/!$&'()*+,;=:@[]", raw[i]) >= 0 || url.PathEscape(c) == c {
			b.WriteString(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", raw[i])
		}
	}
	return b.String()
}
