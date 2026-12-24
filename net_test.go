// Package ci is documented in doc.go.
package ci

// cspell:ignore apihttp synctest

import (
	"bytes"
	"context"
	"encoding/json"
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
	"testing/synctest"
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
	responseStallTimeout, responseReadTimeout = time.Hour, time.Millisecond
	body := io.NopCloser(strings.NewReader("data"))
	canceled := make(chan struct{})
	got := newStallBody(body, func() { close(canceled) })
	defer func() { _ = got.Close() }()
	select {
	case <-canceled:
	case <-time.After(30 * time.Second):
		t.Fatal("the read limit did not cancel the request")
	}
	if got.ReadCloser != body || got.timeout != time.Hour || got.limit != time.Millisecond {
		t.Errorf("newStallBody() timeout %v, limit %v", got.timeout, got.limit)
	}
	// The limit has passed, so the data that is ready does not come through.
	if n, err := got.Read(make([]byte, 8)); n != 0 || err == nil ||
		err.Error() != "response read exceeded 1ms" {
		t.Errorf("stallBody.Read() = %d, %v, want the read limit", n, err)
	}
}

// readerFunc lets a test act in the middle of a read.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func Test_stallBody_Read(t *testing.T) {
	tests := []struct {
		name string
		// fire is "" for a quiet read, "silence" or "limit" for the timer that fires
		// while the inner read runs, "late-silence" or "late-limit" for a deadline
		// that passes during the read while its timer has not run yet.
		fire    string
		timeout time.Duration
		n       int
		err     error
		late    bool
		want    int
		wantErr string
		reads   int
		cancels int
	}{
		{name: "data", n: 4, want: 4, reads: 1},
		{name: "end of body", err: io.EOF, wantErr: "EOF", reads: 1},
		{name: "silence that fires as data arrives wins", fire: "silence", n: 4,
			wantErr: "response stalled for 1s", reads: 1, cancels: 1},
		{name: "the limit that fires during a failed read wraps the failure",
			fire: "limit", timeout: 2 * time.Hour, err: errReadFailure,
			wantErr: "response read exceeded 1m0s: read failure", reads: 1, cancels: 1},
		{name: "the end of the body stays the end after a timer fired", fire: "silence",
			err: io.EOF, wantErr: "EOF", reads: 1, cancels: 1},
		{name: "the limit passed before the read stops data that is ready", late: true,
			wantErr: "response read exceeded 1m0s", cancels: 1},
		{name: "a limit that passes during the read stops the data before its timer",
			fire: "late-limit", n: 4, wantErr: "response read exceeded 1m0s",
			reads: 1, cancels: 1},
		{name: "silence that passes during the read stops the data before its timer",
			fire: "late-silence", n: 4, wantErr: "response stalled for 1s",
			reads: 1, cancels: 1},
		{name: "a failed late read cannot deliver data", fire: "late-silence", n: 4,
			err: errReadFailure, wantErr: "response stalled for 1s: read failure",
			reads: 1, cancels: 1},
		{name: "final data with EOF survives a timer", fire: "silence", n: 4,
			err: io.EOF, want: 4, wantErr: "EOF", reads: 1, cancels: 1},
		{name: "final data with EOF survives a delayed timer", fire: "late-limit", n: 4,
			err: io.EOF, want: 4, wantErr: "EOF", reads: 1},
		{name: "the end of the body is not late when a deadline passed in its read",
			fire: "late-limit", err: io.EOF, wantErr: "EOF", reads: 1},
	}
	for _, tt := range tests {
		// Freeze time while the reader simulates delayed timer callbacks.
		check := func(t *testing.T) {
			reads, cancels := 0, 0
			b := &stallBody{timeout: time.Second, limit: time.Minute,
				end: time.Now().Add(time.Hour), cancel: func() { cancels++ }}
			if tt.timeout != 0 {
				b.timeout = tt.timeout
			}
			if tt.late {
				b.end = time.Now().Add(-time.Second)
			}
			b.ReadCloser = io.NopCloser(readerFunc(func([]byte) (int, error) {
				reads++
				switch tt.fire {
				case "silence":
					b.trip(b.wait)
				case "limit":
					b.trip(nil)
				case "late-silence":
					*b.wait = time.Now().Add(-time.Second)
				case "late-limit":
					b.end = time.Now().Add(-time.Second)
				}
				return tt.n, tt.err
			}))
			got, err := b.Read(make([]byte, 8))
			gotErr := ""
			if err != nil {
				gotErr = err.Error()
			}
			if got != tt.want || gotErr != tt.wantErr || reads != tt.reads ||
				cancels != tt.cancels {
				t.Errorf("stallBody.Read() = %d, %q, reads %d, cancels %d, "+
					"want %d, %q, %d, %d", got, gotErr, reads, cancels, tt.want, tt.wantErr,
					tt.reads, tt.cancels)
			}
		}
		t.Run(tt.name, func(t *testing.T) { synctest.Test(t, check) })
	}
}

func Test_stallBody_Decode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b := &stallBody{timeout: time.Second, limit: time.Minute,
			end: time.Now().Add(time.Minute), cancel: cancel}
		b.ReadCloser = io.NopCloser(readerFunc(func(p []byte) (int, error) {
			time.Sleep(time.Second)
			synctest.Wait()
			return copy(p, `{"id":42}`), nil
		}))
		var value map[string]int
		err := json.NewDecoder(b).Decode(&value)
		if err == nil || err.Error() != "response stalled for 1s" || value != nil ||
			ctx.Err() != context.Canceled {
			t.Errorf("Decode() = %v, %v, context %v, want a stall", value, err, ctx.Err())
		}
	})
}

func Test_stallBody_trip(t *testing.T) {
	const stalled, exceeded = "response stalled for 1s", "response read exceeded 1m0s"
	end := time.Now().Add(time.Hour)
	before, after, tie := end.Add(-time.Second), end.Add(time.Second), end
	tests := []struct {
		name string
		// wait is the silence deadline of the read in progress; fire is "limit",
		// "silence" for the timer of that read or "stale" for one of an ended read.
		wait    *time.Time
		fire    string
		cause   error
		want    string
		cancels int
	}{
		{name: "the limit between reads", fire: "limit", want: exceeded, cancels: 1},
		{name: "silence before the limit", wait: &before, fire: "silence", want: stalled,
			cancels: 1},
		{name: "the limit while the silence of the read is overdue", wait: &before,
			fire: "limit", want: stalled, cancels: 1},
		{name: "the limit before the silence of the read", wait: &after, fire: "limit",
			want: exceeded, cancels: 1},
		{name: "a late silence timer after the limit", wait: &after, fire: "silence",
			want: exceeded, cancels: 1},
		{name: "a tie goes to the limit", wait: &tie, fire: "silence", want: exceeded,
			cancels: 1},
		{name: "a stale silence timer is ignored", wait: &before, fire: "stale"},
		{name: "the first cause stays", wait: &before, fire: "silence",
			cause: errors.New("first cause"), want: "first cause", cancels: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cancels := 0
			b := &stallBody{ReadCloser: io.NopCloser(strings.NewReader("data")),
				timeout: time.Second, limit: time.Minute, cancel: func() { cancels++ },
				end: end, wait: tt.wait, cause: tt.cause}
			switch tt.fire {
			case "limit":
				b.trip(nil)
			case "silence":
				b.trip(b.wait)
			default:
				stale := *tt.wait
				b.trip(&stale)
			}
			got := ""
			if b.cause != nil {
				got = b.cause.Error()
			}
			if got != tt.want || cancels != tt.cancels {
				t.Fatalf("stallBody.trip() cause %q, cancels %d, want %q, %d", got, cancels,
					tt.want, tt.cancels)
			}
			if tt.want == "" {
				return
			}
			// Every later read gives the same cause without reading.
			b.wait = nil
			if n, err := b.Read(make([]byte, 8)); n != 0 || err == nil ||
				err.Error() != tt.want {
				t.Errorf("stallBody.Read() after trip = %d, %v, want %q", n, err, tt.want)
			}
		})
	}
}

func Test_stallBody_silence(t *testing.T) {
	originalStall, originalRead := responseStallTimeout, responseReadTimeout
	t.Cleanup(func() {
		responseStallTimeout, responseReadTimeout = originalStall, originalRead
	})
	t.Run("a silent read fails", func(t *testing.T) {
		responseStallTimeout, responseReadTimeout = 100*time.Millisecond, time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b := newStallBody(io.NopCloser(readerFunc(func([]byte) (int, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		})), cancel)
		defer func() { _ = b.Close() }()
		done := make(chan error, 1)
		go func() {
			_, err := b.Read(make([]byte, 8))
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || err.Error() != "response stalled for 100ms: context canceled" {
				t.Errorf("stallBody.Read() error = %v, want the stall", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the silence timer did not stop the read")
		}
	})
	check := func(t *testing.T) {
		responseStallTimeout, responseReadTimeout = 100*time.Millisecond, time.Hour
		var canceled atomic.Bool
		b := newStallBody(io.NopCloser(strings.NewReader("data")),
			func() { canceled.Store(true) })
		defer func() { _ = b.Close() }()
		// The consumer is busy for longer than the stall timeout before it reads.
		time.Sleep(300 * time.Millisecond)
		data, err := io.ReadAll(b)
		if string(data) != "data" || err != nil || canceled.Load() {
			t.Errorf("io.ReadAll() = %q, %v, canceled %t, want the body uncanceled", data,
				err, canceled.Load())
		}
	}
	t.Run("a slow consumer is not a silent body", func(t *testing.T) {
		synctest.Test(t, check)
	})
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
				deadline:   time.NewTimer(time.Hour),
			}
			if err := b.Close(); (err != nil) != tt.wantErr {
				t.Errorf("stallBody.Close() error = %v, wantErr %v", err, tt.wantErr)
			}
			if b.deadline.Stop() {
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
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	future := now.Add(90 * time.Second)
	const longest = time.Duration(1<<63 - 1)
	tests := []struct {
		value string
		want  time.Duration
		ok    bool
	}{
		{"60", time.Minute, true}, {" 060\t", time.Minute, true}, {"0", 0, true},
		{"-5", 0, false}, {"+5", 0, false}, {"soon", 0, false}, {"", 0, false},
		{"5.0", 0, false}, {"6\xff", 0, false}, {"999999999999999999999x", 0, false},
		{"9223372036", 9223372036 * time.Second, true}, {"9223372037", longest, true},
		{"18446744073709551615", longest, true}, {"999999999999999999999", longest, true},
		{"60\u00a0", 0, false}, {"\u00a0" + future.Format(http.TimeFormat), 0, false},
		{"Tue, 22 Dec 2026 12:01:30.5 GMT", 0, false},
		{"Tue, 22 Dec 2026 12:01:30,500 GMT", 0, false},
		{"Tuesday, 22-Dec-26 12:01:30.500 GMT", 0, false},
		{"Tuesday, 22-Dec-26 12:01:30,5 GMT", 0, false},
		{"Tue Dec 22 12:01:30.5 2026", 0, false}, {"Tue Dec 22 12:01:30,5 2026", 0, false},
		{future.Format(http.TimeFormat), 90 * time.Second, true},
		{future.Format("Monday, 02-Jan-06 15:04:05 GMT"), 90 * time.Second, true},
		{future.Format(time.ANSIC), 90 * time.Second, true},
		{now.Add(-time.Hour).Format(http.TimeFormat), 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			got, ok := retryAfter(tt.value, now)
			if got != tt.want || ok != tt.ok {
				t.Errorf("retryAfter(%q) = %v, %v; want %v, %v",
					tt.value, got, ok, tt.want, tt.ok)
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
