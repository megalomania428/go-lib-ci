// Package ci is documented in doc.go.
package ci

// cspell:ignore apihttp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewHTTPClient(t *testing.T) {
	tests := []struct {
		name           string
		connectTimeout time.Duration
		transport      http.RoundTripper
	}{
		{name: "default timeout", connectTimeout: 5 * time.Second},
		{name: "zero timeout still produces a client", connectTimeout: 0},
		{name: "non-Transport default does not panic", connectTimeout: 5 * time.Second,
			transport: stubTransport{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.transport != nil {
				orig := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = orig })
				http.DefaultTransport = tt.transport
			}
			got := NewHTTPClient(tt.connectTimeout)
			if got == nil {
				t.Fatalf("NewHTTPClient() returned nil")
			}
			tr, ok := got.Transport.(*http.Transport)
			if !ok {
				t.Fatalf("expected *http.Transport, got %T", got.Transport)
			}
			if tr.TLSHandshakeTimeout != tt.connectTimeout {
				t.Errorf("TLSHandshakeTimeout = %v, want %v", tr.TLSHandshakeTimeout,
					tt.connectTimeout)
			}
			if tr.ResponseHeaderTimeout != tt.connectTimeout {
				t.Errorf("ResponseHeaderTimeout = %v, want %v", tr.ResponseHeaderTimeout,
					tt.connectTimeout)
			}
			if tr.DialContext == nil {
				t.Errorf("DialContext must be set")
			}
			if !tr.DisableKeepAlives {
				t.Errorf("DisableKeepAlives = false, want true")
			}
		})
	}
}

func TestNewHTTPClientNoKeepAlive(t *testing.T) {
	c := NewHTTPClient(5 * time.Second)
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport = %T, want *http.Transport", c.Transport)
	}
	if !tr.DisableKeepAlives {
		t.Fatal("DisableKeepAlives = false, want true")
	}
}

func Test_transportIdleCloser(t *testing.T) {
	t.Run("nil client returns nil", func(t *testing.T) {
		if transportIdleCloser(nil) != nil {
			t.Error("expected nil for nil client")
		}
	})
	t.Run("http.Transport is returned", func(t *testing.T) {
		c := &http.Client{Transport: &http.Transport{}}
		if transportIdleCloser(c) == nil {
			t.Error("expected non-nil for *http.Transport")
		}
	})
	t.Run("non-closeIdler transport returns nil", func(t *testing.T) {
		c := &http.Client{Transport: stubTransport{}}
		if transportIdleCloser(c) != nil {
			t.Error("expected nil for transport without CloseIdleConnections")
		}
	})
}

// TestNewHTTPClientRedirect sends each credential through a redirect: the two servers
// differ only in port, which net/http alone treats as the same host.
func TestNewHTTPClientRedirect(t *testing.T) {
	seen := make(chan http.Header, 1)
	var loops atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/loop" {
			loops.Add(1)
			http.Redirect(w, r, "/loop", http.StatusFound)
			return
		}
		seen <- r.Header.Clone()
	})
	first := httptest.NewServer(handler)
	t.Cleanup(first.Close)
	second := httptest.NewServer(handler)
	t.Cleanup(second.Close)
	via := func(server *httptest.Server, to string) string {
		return server.URL + "/?to=" + url.QueryEscape(to)
	}
	type test struct {
		name     string
		url      string
		key      string
		wantKept bool
	}
	var tests []test
	for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie",
		"X-Vault-Token"} {
		tests = append(tests,
			test{name: "same origin keeps " + key, url: via(first, first.URL+"/end"),
				key: key, wantKept: true},
			test{name: "other port drops " + key, url: via(first, second.URL+"/end"),
				key: key})
	}
	tests = append(tests,
		test{name: "return to the first origin drops Authorization",
			url: via(first, via(second, first.URL+"/end")), key: "Authorization"},
		test{name: "a hop inside the new origin drops X-Vault-Token",
			url: via(first, via(second, second.URL+"/end")), key: "X-Vault-Token"},
		test{name: "lower-case key is dropped", url: via(first, second.URL+"/end"),
			key: "authorization"})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
				tt.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header["X-Keep"] = []string{"kept"}
			req.Header[tt.key] = []string{"secret"}
			resp, err := NewHTTPClient(5 * time.Second).Do(req)
			if err != nil {
				t.Fatalf("Do() error = %v", err)
			}
			_ = resp.Body.Close()
			var got http.Header
			select {
			case got = <-seen:
			case <-time.After(30 * time.Second):
				t.Fatal("the redirect target got no request")
			}
			if got.Get("X-Keep") != "kept" {
				t.Errorf("X-Keep = %q, want kept", got.Get("X-Keep"))
			}
			if _, kept := got[http.CanonicalHeaderKey(tt.key)]; kept != tt.wantKept {
				t.Errorf("%s kept = %t, want %t", tt.key, kept, tt.wantKept)
			}
		})
	}
	t.Run("stops after 10 redirects", func(t *testing.T) {
		resp, err := NewHTTPClient(5 * time.Second).Get(first.URL + "/loop")
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
			t.Errorf("Get() error = %v, want the redirect limit", err)
		}
		if got := loops.Load(); got != 10 {
			t.Errorf("/loop got %d requests, want 10", got)
		}
	})
}

func Test_sameOrigin(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "default http port", a: "http://h/a", b: "http://h:80/b", want: true},
		{name: "default https port", a: "https://h:443", b: "https://h", want: true},
		{name: "host case", a: "https://Example.com", b: "https://example.com",
			want: true},
		{name: "unknown scheme without port", a: "ftp://h", b: "ftp://h", want: true},
		{name: "scheme", a: "https://h", b: "http://h"},
		{name: "host", a: "https://h", b: "https://g"},
		{name: "port", a: "http://h:8080", b: "http://h:8081"},
		{name: "scheme on the same port", a: "https://h:8443", b: "http://h:8443"},
		{name: "Unicode case is another host", a: "http://ς.test", b: "http://σ.test"},
		{name: "port with leading zeros", a: "http://h:08443", b: "http://h:8443",
			want: true},
		{name: "zero port", a: "http://h:000", b: "http://h:0", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, errA := url.Parse(tt.a)
			b, errB := url.Parse(tt.b)
			if errA != nil || errB != nil {
				t.Fatal(errA, errB)
			}
			if got := sameOrigin(a, b); got != tt.want {
				t.Errorf("sameOrigin(%q, %q) = %t, want %t", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

func Test_newStallBody(t *testing.T) {
	originalStall, originalRead := responseStallTimeout, responseReadTimeout
	t.Cleanup(func() {
		responseStallTimeout, responseReadTimeout = originalStall, originalRead
	})
	type args struct {
		body         io.ReadCloser
		stall, limit time.Duration
	}
	tests := []struct {
		name                 string
		args                 args
		wantStalled, expired bool
	}{
		{name: "cancels silent body", args: args{io.NopCloser(strings.NewReader("")),
			time.Millisecond, time.Hour}, wantStalled: true},
		{name: "cancels slow body", args: args{io.NopCloser(strings.NewReader("")),
			time.Hour, time.Millisecond}, expired: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responseStallTimeout, responseReadTimeout = tt.args.stall, tt.args.limit
			canceled := make(chan struct{})
			got := newStallBody(tt.args.body, func() { close(canceled) })
			defer func() { _ = got.Close() }()
			select {
			case <-canceled:
			case <-time.After(5 * time.Second):
				t.Fatal("body was not canceled")
			}
			if got.ReadCloser != tt.args.body || got.timeout != tt.args.stall ||
				got.limit != tt.args.limit || got.stalled.Load() != tt.wantStalled ||
				got.expired.Load() != tt.expired {
				t.Errorf("newStallBody() timeout %v, limit %v, stalled %t, expired %t",
					got.timeout, got.limit, got.stalled.Load(), got.expired.Load())
			}
		})
	}
}
func Test_stallBody_Read(t *testing.T) {
	type fields struct {
		ReadCloser io.ReadCloser
		timeout    time.Duration
		stalled    bool
		expired    bool
	}
	type args struct {
		p []byte
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    int
		wantErr string
	}{
		{name: "data", fields: fields{ReadCloser: io.NopCloser(strings.NewReader("data")),
			timeout: time.Hour}, args: args{make([]byte, 8)}, want: 4},
		{name: "end of body", fields: fields{ReadCloser: io.NopCloser(strings.NewReader("")),
			timeout: time.Hour}, args: args{make([]byte, 8)}, wantErr: "EOF"},
		{name: "stalled", fields: fields{ReadCloser: io.NopCloser(errorReader{}),
			timeout: time.Second, stalled: true}, args: args{make([]byte, 8)},
			wantErr: "response stalled for 1s: read failure"},
		{name: "expired", fields: fields{ReadCloser: io.NopCloser(errorReader{}),
			timeout: time.Second, expired: true}, args: args{make([]byte, 8)},
			wantErr: "response read exceeded 1s: read failure"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &stallBody{
				ReadCloser: tt.fields.ReadCloser,
				timeout:    tt.fields.timeout,
				limit:      tt.fields.timeout,
				timer:      time.NewTimer(tt.fields.timeout),
			}
			defer b.timer.Stop()
			b.stalled.Store(tt.fields.stalled)
			b.expired.Store(tt.fields.expired)
			got, err := b.Read(tt.args.p)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("stallBody.Read() error = %v, wantErr %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("stallBody.Read() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("stallBody.Read() = %v, want %v", got, tt.want)
			}
		})
	}
}

type failingCloser struct{ io.Reader }

func (failingCloser) Close() error { return errors.New("close failure") }
func Test_stallBody_Close(t *testing.T) {
	type fields struct {
		ReadCloser io.ReadCloser
	}
	tests := []struct {
		name    string
		fields  fields
		wantErr bool
	}{
		{name: "stops timer", fields: fields{io.NopCloser(strings.NewReader(""))}},
		{name: "close failure", fields: fields{failingCloser{strings.NewReader("")}},
			wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &stallBody{
				ReadCloser: tt.fields.ReadCloser,
				timeout:    time.Hour,
				timer:      time.NewTimer(time.Hour),
				deadline:   time.NewTimer(time.Hour),
			}
			if err := b.Close(); (err != nil) != tt.wantErr {
				t.Errorf("stallBody.Close() error = %v, wantErr %v", err, tt.wantErr)
			}
			if b.timer.Stop() || b.deadline.Stop() {
				t.Error("stallBody.Close() left a timer running")
			}
		})
	}
}
func Test_newAPIHTTPClient(t *testing.T) {
	original := requestWriteTimeout
	requestWriteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { requestWriteTimeout = original })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(server.Close)
	stalled, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stalled.Close() })
	go func() {
		// Accepted connections stay open and unread until the listener closes.
		var conns []net.Conn
		for {
			conn, err := stalled.Accept()
			if err != nil {
				for _, conn := range conns {
					_ = conn.Close()
				}
				return
			}
			conns = append(conns, conn)
		}
	}()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	tests := []struct {
		name    string
		url     string
		size    int
		want    string
		wantErr func(error) bool
	}{
		{name: "sends request", url: server.URL, size: 1 << 20, want: "ok"},
		{name: "peer stops reading", url: "http://" + stalled.Addr().String(),
			size: 64 << 20, wantErr: func(err error) bool {
				return errors.Is(err, os.ErrDeadlineExceeded)
			}},
		{name: "dial failure", url: "http://" + closed.Addr().String(),
			wantErr: requestUnsent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, tt.url,
				bytes.NewReader(make([]byte, tt.size)))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := newAPIHTTPClient().Do(req)
			if tt.wantErr != nil {
				if err == nil || !tt.wantErr(err) {
					t.Fatalf("newAPIHTTPClient().Do() error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("newAPIHTTPClient().Do() error = %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if got, err := io.ReadAll(resp.Body); err != nil || string(got) != tt.want {
				t.Errorf("newAPIHTTPClient().Do() = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}
func Test_writeDeadlineConn_Write(t *testing.T) {
	reading, peer := net.Pipe()
	go func() { _, _ = io.Copy(io.Discard, peer) }()
	stalled, silent := net.Pipe()
	closed, _ := net.Pipe()
	_ = closed.Close()
	t.Cleanup(func() {
		for _, conn := range []net.Conn{reading, peer, stalled, silent} {
			_ = conn.Close()
		}
	})
	type fields struct {
		Conn    net.Conn
		timeout time.Duration
	}
	type args struct {
		p []byte
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    int
		wantErr error
	}{
		{name: "writes data", fields: fields{reading, time.Second},
			args: args{[]byte("data")}, want: 4},
		{name: "peer stops reading", fields: fields{stalled, 10 * time.Millisecond},
			args: args{[]byte("data")}, wantErr: os.ErrDeadlineExceeded},
		{name: "closed connection", fields: fields{closed, time.Second},
			args: args{[]byte("data")}, wantErr: io.ErrClosedPipe},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &writeDeadlineConn{
				Conn:    tt.fields.Conn,
				timeout: tt.fields.timeout,
			}
			got, err := c.Write(tt.args.p)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("writeDeadlineConn.Write() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("writeDeadlineConn.Write() = %v, want %v", got, tt.want)
			}
		})
	}
}
func Test_retryAfter(t *testing.T) {
	tests := []struct {
		value string
		want  time.Duration
	}{
		{value: "60", want: time.Minute},
		{value: "-5", want: -5 * time.Second},
		{value: "soon"},
		{value: ""},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			if got := retryAfter(tt.value); got != tt.want {
				t.Errorf("retryAfter(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}
func Test_errorBody(t *testing.T) {
	tests := []struct {
		name    string
		r       io.Reader
		want    string
		wantErr error
	}{
		{name: "trims", r: strings.NewReader(" boom\n"), want: "boom"},
		{name: "keeps the limit", r: strings.NewReader(strings.Repeat("x", 9000)),
			want: strings.Repeat("x", 8192)},
		{name: "read failure keeps the text",
			r:    io.MultiReader(strings.NewReader(" part "), errorReader{}),
			want: "part", wantErr: errReadFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := errorBody(tt.r)
			if !errors.Is(err, tt.wantErr) || got != tt.want {
				t.Errorf("errorBody() = %d bytes, %v, want %d bytes, %v", len(got), err,
					len(tt.want), tt.wantErr)
			}
		})
	}
}

// Test_errorBodyCallers checks that downloads and release lookups show an error body
// longer than the 512 bytes they used to keep.
func Test_errorBodyCallers(t *testing.T) {
	body := strings.Repeat("a", 600) + "tail"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		_ *http.Request) {
		http.Error(w, body, http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	tests := []struct {
		name string
		call func() error
	}{
		{name: "download", call: func() error {
			return callDownloadOnce(context.Background(), &DownloadOptions{
				Name: "body.bin", HTTPClient: srv.Client(), NoProgressBar: true,
				StallTimeout: -1}, srv.URL, filepath.Join(t.TempDir(), "body.bin"))
		}},
		{name: "release lookup", call: func() error {
			c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubAnonymous(true),
				WithGitHubAPIBaseURL(srv.URL), WithGitHubHTTPClient(srv.Client()))
			if err != nil {
				return err
			}
			_, err = c.releaseAsset(context.Background(), "", "asset.bin")
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); err == nil || !strings.HasSuffix(err.Error(), ": "+body) {
				t.Errorf("error = %v, want the whole body at the end", err)
			}
		})
	}
}
