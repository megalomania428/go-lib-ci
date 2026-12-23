// Package ci is documented in doc.go.
// cspell:ignore alives apihttp
package ci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// responseStallTimeout allows tests to trigger a silent response body quickly.
var responseStallTimeout = defaultStallTimeout

// responseReadTimeout caps the whole body read; tests shorten it to hit the deadline.
var responseReadTimeout = 2 * time.Minute

// requestWriteTimeout fails a request write that makes no progress; tests shorten it.
var requestWriteTimeout = defaultStallTimeout

// closeIdler is implemented by *http.Transport and lets Retry drop pooled
// idle connections between attempts, so a retry after a request that hung
// awaiting response headers re-dials instead of reusing the dead connection.
type closeIdler interface {
	CloseIdleConnections()
}

// transportIdleCloser returns the client's transport as a closeIdler when it
// implements CloseIdleConnections (as *http.Transport does), so Retry can drop
// pooled idle connections between attempts. It returns nil otherwise, which
// keeps the previous behavior.
func transportIdleCloser(client *http.Client) closeIdler {
	if client == nil {
		return nil
	}
	if c, ok := client.Transport.(closeIdler); ok {
		return c
	}
	return nil
}

// NewHTTPClient builds an *http.Client tuned for the same reliability
// primitives FetchURL and FetchGitHubRelease use: it clones
// http.DefaultTransport, sets ResponseHeaderTimeout and TLSHandshakeTimeout to
// connectTimeout, and dials with a matching net.Dialer.
//
// Once a redirect changes origin (scheme, host or port), all later hops drop the
// Authorization, Proxy-Authorization, Cookie and X-Vault-Token headers of the request.
// Cookies from a Jar and credentials in a redirect URL are added after that check, so
// they follow the rules of the Jar and the URL. A custom CheckRedirect replaces both
// this and the limit of 10 redirects.
//
// Keep-alive is deliberately disabled: every request opens a fresh connection
// (and a fresh proxy CONNECT). The library's network calls are sequential with
// backoff between attempts, so connection reuse buys nothing; worse, a request
// that hangs awaiting response headers leaves the dead connection in the idle
// pool, and the next Retry attempt would reuse it instead of re-dialing.
// Disabling keep-alive forces the retry to rebuild the connection.
func NewHTTPClient(connectTimeout time.Duration) *http.Client {
	defaultTr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		defaultTr = &http.Transport{}
	}
	tr := defaultTr.Clone()
	tr.ResponseHeaderTimeout = connectTimeout
	tr.TLSHandshakeTimeout = connectTimeout
	dialer := &net.Dialer{
		Timeout: connectTimeout,
	}
	tr.DialContext = dialer.DialContext
	tr.DisableKeepAlives = true
	return &http.Client{Transport: tr, CheckRedirect: checkRedirect}
}

// checkRedirect keeps the default limit of 10 redirects. net/http copies the headers
// of the first request into every hop and drops some credentials only on a host
// change, so the whole chain is checked again on each hop.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	for i, prev := range via {
		next := req
		if i+1 < len(via) {
			next = via[i+1]
		}
		if !sameOrigin(prev.URL, next.URL) {
			dropCredentials(req.Header)
			break
		}
	}
	return nil
}

// sameOrigin compares scheme, host and port, an omitted port meaning the default one.
// Hosts fold only ASCII letters: Unicode folding joins names that IDNA keeps apart.
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		asciiLower(a.Hostname()) == asciiLower(b.Hostname()) &&
		originPort(a) == originPort(b)
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// originPort drops leading zeros, because the dialer reads 08443 as port 8443.
func originPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		if port = strings.TrimLeft(port, "0"); port == "" {
			return "0"
		}
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// dropCredentials matches keys without regard to case, because SetHeaders callbacks
// may write to the header map directly and net/http copies such keys as they are.
func dropCredentials(h http.Header) {
	for key := range h {
		for _, name := range []string{"Authorization", "Proxy-Authorization", "Cookie",
			"X-Vault-Token"} {
			if strings.EqualFold(key, name) {
				delete(h, key)
			}
		}
	}
}

// newAPIHTTPClient bounds every request write, because ResponseHeaderTimeout starts only
// after the body is sent and a peer that stops reading an upload would block Do forever.
func newAPIHTTPClient() *http.Client {
	h := NewHTTPClient(defaultConnectTimeout)
	tr, _ := h.Transport.(*http.Transport)
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &writeDeadlineConn{Conn: conn, timeout: requestWriteTimeout}, nil
	}
	return h
}

// writeDeadlineConn fails a single write that stays blocked for longer than timeout.
type writeDeadlineConn struct {
	net.Conn
	timeout time.Duration
}

func (c *writeDeadlineConn) Write(p []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

// requestUnsent reports a failed connection, so the server never received the request.
func requestUnsent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// stallBody cancels the request when the response body stays silent for longer than
// timeout, because ResponseHeaderTimeout no longer applies once headers arrive. The
// deadline is never reset, so a server dripping bytes cannot extend the read forever.
type stallBody struct {
	io.ReadCloser
	timeout, limit  time.Duration
	timer, deadline *time.Timer
	stalled         atomic.Bool
	expired         atomic.Bool
}

func newStallBody(body io.ReadCloser, cancel context.CancelFunc) *stallBody {
	b := &stallBody{ReadCloser: body, timeout: responseStallTimeout,
		limit: responseReadTimeout}
	b.timer = time.AfterFunc(b.timeout, func() {
		b.stalled.Store(true)
		cancel()
	})
	b.deadline = time.AfterFunc(b.limit, func() {
		b.expired.Store(true)
		cancel()
	})
	return b
}
func (b *stallBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(b.timeout)
	}
	if err != nil && b.stalled.Load() {
		err = fmt.Errorf("response stalled for %s: %w", b.timeout, err)
	} else if err != nil && b.expired.Load() {
		err = fmt.Errorf("response read exceeded %s: %w", b.limit, err)
	}
	return n, err
}
func (b *stallBody) Close() error {
	b.timer.Stop()
	b.deadline.Stop()
	return b.ReadCloser.Close()
}

// retryAfter reads Retry-After as strconv.Atoi reads seconds; text that is not a
// number gives no wait.
func retryAfter(value string) time.Duration {
	seconds, _ := strconv.Atoi(value)
	return time.Duration(seconds) * time.Second
}

// errorBodyLimit bounds the part of an error body kept for the error message.
const errorBodyLimit = 8192

// errorBody returns the trimmed start of an error body. The text read before a read
// failure comes back with the error, so callers that ignore the error still show it.
func errorBody(r io.Reader) (string, error) {
	body, err := io.ReadAll(io.LimitReader(r, errorBodyLimit))
	return strings.TrimSpace(string(body)), err
}
