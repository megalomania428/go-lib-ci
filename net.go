// Package ci is documented in doc.go.
// cspell:ignore alives apihttp
package ci

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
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

// stallBody cancels a request when a Read stalls or the total time since headers
// runs out. The fixed limit catches slow drips; timing silence only during Read
// avoids penalizing slow consumers.
//
// A timeout discards late bytes unless the read also reports EOF, which marks
// a complete body.
type stallBody struct {
	io.ReadCloser
	timeout, limit time.Duration
	cancel         context.CancelFunc
	// end is when limit runs out; deadline cancels the request at end.
	end      time.Time
	deadline *time.Timer
	mu       sync.Mutex
	// wait is the silence deadline of the read in progress, nil between reads.
	wait *time.Time
	// cause is the first watchdog failure; once set, every read returns it.
	cause error
}

func newStallBody(body io.ReadCloser, cancel context.CancelFunc) *stallBody {
	b := &stallBody{ReadCloser: body, timeout: responseStallTimeout,
		limit: responseReadTimeout, cancel: cancel}
	b.end = time.Now().Add(b.limit)
	b.deadline = time.AfterFunc(b.limit, func() { b.trip(nil) })
	return b
}

func (b *stallBody) expired() error {
	return errors.New("response read exceeded " + b.limit.String())
}

func (b *stallBody) stalled() error {
	return errors.New("response stalled for " + b.timeout.String())
}

// overdue names the cause for the deadlines that have passed by now, wait being the
// silence deadline of the read or nil; the earlier deadline wins and the limit wins
// a tie. It returns nil while no deadline has passed.
func (b *stallBody) overdue(now time.Time, wait *time.Time) error {
	if wait != nil && !now.Before(*wait) && wait.Before(b.end) {
		return b.stalled()
	}
	if !now.Before(b.end) {
		return b.expired()
	}
	return nil
}

// trip ignores stale silence timers by matching the read's wait pointer (nil for
// the overall limit). Callback order is unpredictable, so the earlier deadline
// determines the cause and the limit wins ties.
func (b *stallBody) trip(wait *time.Time) {
	b.mu.Lock()
	if wait != nil && wait != b.wait {
		b.mu.Unlock()
		return
	}
	if b.cause == nil {
		b.cause = b.expired()
		if b.wait != nil && b.wait.Before(b.end) {
			b.cause = b.stalled()
		}
	}
	b.mu.Unlock()
	b.cancel()
}

func (b *stallBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	// A busy consumer may come back past the limit with data ready; the limit still
	// applies, and it cancels the request even when its timer has not run yet.
	late := b.cause == nil
	if late {
		b.cause = b.overdue(time.Now(), nil)
		late = b.cause != nil
	}
	if cause := b.cause; cause != nil {
		b.mu.Unlock()
		if late {
			b.cancel()
		}
		return 0, cause
	}
	// Silence counts only while a read waits, so a slow consumer never stalls a body
	// that has already arrived; every read gets its own timer.
	wait := time.Now().Add(b.timeout)
	b.wait = &wait
	silence := time.AfterFunc(b.timeout, func() { b.trip(&wait) })
	b.mu.Unlock()
	n, err := b.ReadCloser.Read(p)
	silence.Stop()
	b.mu.Lock()
	b.wait = nil
	// A timer may run late under load, so a deadline that passed during the read
	// applies even when its callback has not run yet; the end of the body is not late.
	late = b.cause == nil && !errors.Is(err, io.EOF)
	if late {
		b.cause = b.overdue(time.Now(), &wait)
		late = b.cause != nil
	}
	cause := b.cause
	b.mu.Unlock()
	if late {
		b.cancel()
	}
	// The end of the body stays the end even when a timer fired as it arrived.
	if cause == nil || errors.Is(err, io.EOF) {
		return n, err
	}
	// A decoder can accept a complete value before checking the read error.
	// Never expose a late chunk to it.
	if err == nil {
		return 0, cause
	}
	return 0, fmt.Errorf("%w: %w", cause, err)
}

func (b *stallBody) Close() error {
	b.deadline.Stop()
	return b.ReadCloser.Close()
}

// decimalSeconds checks the whole field: ParseUint can overflow before seeing junk.
func decimalSeconds(text string) (uint64, bool) {
	if text == "" || strings.Trim(text, "0123456789") != "" {
		return 0, false
	}
	// On overflow ParseUint returns MaxUint64, which exceeds any retry budget.
	seconds, _ := strconv.ParseUint(text, 10, 64)
	return seconds, true
}

// retryAfter distinguishes a valid zero delay from a missing or invalid field.
func retryAfter(value string, now time.Time) (time.Duration, bool) {
	text := strings.Trim(value, " \t")
	if seconds, ok := decimalSeconds(text); ok {
		if seconds > math.MaxInt64/uint64(time.Second) {
			return math.MaxInt64, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	// ParseTime accepts fractional seconds, but HTTP dates do not.
	if strings.ContainsAny(text[strings.LastIndexByte(text, ':')+1:], ".,") {
		return 0, false
	}
	deadline, err := http.ParseTime(text)
	if err != nil {
		return 0, false
	}
	return max(0, deadline.Sub(now)), true
}

// errorBodyLimit bounds the part of an error body kept for the error message.
const errorBodyLimit = 8192

// errorBody returns the trimmed start of an error body. The text read before a read
// failure comes back with the error, so callers that ignore the error still show it.
func errorBody(r io.Reader) (string, error) {
	body, err := io.ReadAll(io.LimitReader(r, errorBodyLimit))
	return strings.TrimSpace(string(body)), err
}

// dialableHost accepts a URL with a host and a port the transport can dial: net/url
// takes an empty host, a malformed IP literal and any digits as a port.
func dialableHost(u *url.URL) bool {
	host := u.Hostname()
	if host == "" {
		return false
	}
	if strings.HasPrefix(u.Host, "[") || strings.Contains(host, ":") {
		if _, err := netip.ParseAddr(host); err != nil {
			return false
		}
	}
	_, err := strconv.ParseUint(u.Port(), 10, 16)
	return u.Port() == "" || err == nil
}

// validBaseURL is the rule of every API base: HTTP(S) with a dialable host and no
// credentials, query or fragment; a path prefix is allowed.
//
// The authority is taken after the first scheme separator, so a URL nested in the
// path of a proxy base cannot hide userinfo. White space, control characters and
// backslashes, which parsers split differently, fail anywhere.
func validBaseURL(raw string) bool {
	_, rest, _ := strings.Cut(raw, ":")
	rest, nested := strings.CutPrefix(rest, "//")
	authority, _, _ := strings.Cut(rest, "/")
	unsafe := func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }
	if !nested || authority == "" || strings.Contains(authority, "@") ||
		strings.ContainsAny(raw, `\?#`) || strings.IndexFunc(raw, unsafe) >= 0 {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && dialableHost(u)
}

// validHeaderValue rejects the bytes net/http refuses in a header value, so a bad
// token fails at construction instead of on every request.
func validHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; b == 0x7f || (b < ' ' && b != '\t') {
			return false
		}
	}
	return true
}
