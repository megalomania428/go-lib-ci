// Package ci is documented in doc.go.
package ci

// cspell:ignore apos asecret Asecret ecret headtail meminfo Mkfifo QUOT secretx ufeff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"
)

func TestNewTelegramClient(t *testing.T) {
	if _, err := NewTelegramClient(); !errors.Is(err, ErrMissingOption) {
		t.Fatal(err)
	}
	if _, err := NewTelegramClient(WithTelegramToken(" ")); err == nil {
		t.Fatal("empty bot token")
	}
	c, err := NewTelegramClient(
		WithTelegramToken("123:token"),
		WithTelegramHTTPClient(nil),
		WithTelegramStderr(nil),
	)
	if err != nil || c.server != "https://api.telegram.org" || c.http == nil ||
		c.stderr == nil {
		t.Fatalf("%v %v", c, err)
	}
	if tr, ok := c.http.Transport.(*http.Transport); !ok ||
		tr.ResponseHeaderTimeout != defaultConnectTimeout {
		t.Fatalf("default HTTP client has no timeout: %+v", c.http.Transport)
	}
	if got := (&TelegramAPIError{
		Code:        400,
		Description: "bad",
	}).Error(); got != "Telegram API 400: bad" {
		t.Fatal(got)
	}
	c, err = NewTelegramClient(WithTelegramToken(" 123:token\n"))
	if err != nil || c.token != "123:token" {
		t.Fatalf("token is not trimmed: %v %v", c, err)
	}
	for _, token := range []string{"x?", "x/y", "x%", "x#", "x x", "é"} {
		if _, err := NewTelegramClient(WithTelegramToken(token)); err == nil ||
			strings.Contains(err.Error(), token) {
			t.Errorf("token %q: %v", token, err)
		}
	}
	for _, server := range []string{
		"", "http://[", "http:///api", "ftp://x", "https://a@b", "https://x?y",
		"https://x#y", "https://x\ny", `https://x\y`, "https://x y", "https://x:99999",
		"https:/u:p@proxy/https://api.telegram.org", "https:proxy/https://api.telegram.org",
		"https:///u@p/https://host",
	} {
		if _, err := NewTelegramClient(WithTelegramToken("123:token"),
			WithTelegramServerURL(server)); err == nil || strings.Contains(err.Error(), "@") {
			t.Errorf("server %q: %v", server, err)
		}
	}
	c, err = NewTelegramClient(WithTelegramToken("123:token"),
		WithTelegramServerURL("HTTPS://proxy/https://host/@x/"))
	if err != nil || c.server != "HTTPS://proxy/https://host/@x" {
		t.Fatalf("proxy base with a nested URL: %v %v", c, err)
	}
}

func telegramTestClient(
	t *testing.T,
	server *httptest.Server,
	backoff BackoffOptions,
) *TelegramClient {
	t.Helper()
	c, err := NewTelegramClient(
		WithTelegramToken("123:token"),
		WithTelegramServerURL(server.URL+"/"),
		WithTelegramHTTPClient(
			server.Client(),
		),
		WithTelegramBackoff(backoff),
		WithTelegramStderr(io.Discard),
	)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func TestTelegramClient_SendRichPost(t *testing.T) {
	ctx := context.Background()
	files := []string{
		filepath.Join(t.TempDir(), "a[1].txz"),
		filepath.Join(t.TempDir(), "a[1].txz"),
	}
	for i, file := range files {
		if err := os.WriteFile(file, []byte(fmt.Sprint(i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if r.URL.Path != "/bot123:token/sendRichMessage" {
				t.Errorf("unexpected call %s", r.URL.Path)
			}
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = r.MultipartForm.RemoveAll() }()
			if r.FormValue("chat_id") != "@channel" ||
				r.FormValue("disable_notification") != "true" {
				t.Error("post fields")
			}
			var rich struct {
				Markdown string `json:"markdown"`
				Media    []struct {
					ID    string `json:"id"`
					Media struct {
						Type  string `json:"type"`
						Media string `json:"media"`
					} `json:"media"`
				} `json:"media"`
			}
			if err := json.Unmarshal([]byte(r.FormValue("rich_message")), &rich); err != nil {
				t.Error(err)
			}
			if len(rich.Media) != 2 ||
				rich.Markdown != "# Notes\n\n[a\\[1\\]\\.txz](tg://document?id=doc"+
					"0)\n\n[a\\[1\\]\\.txz](tg://document?id=doc1)" {
				t.Errorf("rich %+v", rich)
			}
			for i := range files {
				id := fmt.Sprintf("doc%d", i)
				name := id + "-a[1].txz"
				if rich.Media[i].ID != id || rich.Media[i].Media.Media != "attach://"+name ||
					rich.Media[i].Media.Type != "document" {
					t.Error("media reference")
				}
				file, _, err := r.FormFile(name)
				if err != nil {
					t.Error(err)
					continue
				}
				data, err := io.ReadAll(file)
				_ = file.Close()
				if err != nil || string(data) != fmt.Sprint(i) {
					t.Errorf("file %q %v", data, err)
				}
			}
			if calls == 1 {
				w.WriteHeader(429)
				_, _ = io.WriteString(w, `{"ok":false,"error_code":429}`)
				return
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
		}),
	)
	defer server.Close()
	c := telegramTestClient(t, server, fastBackoff())
	if calls != 0 {
		t.Fatal("constructor called getMe")
	}
	for _, opts := range [][]PostOption{nil, {WithPostChat("@channel")}} {
		if err := c.SendRichPost(ctx, opts...); !errors.Is(err, ErrMissingOption) {
			t.Fatal(err)
		}
	}
	err := c.SendRichPost(
		ctx,
		WithPostChat("@channel"),
		WithPostMarkdown("# Notes"),
		WithPostDocuments(files...),
		WithPostSilent(true),
	)
	if err != nil || calls != 2 {
		t.Fatalf("%d %v", calls, err)
	}
	if err := c.SendRichPost(
		ctx,
		WithPostChat("x"),
		WithPostMarkdown("notes"),
		WithPostDocuments(files[0], "/missing/document"),
	); err == nil {
		t.Fatal("open error")
	}
	if err := c.SendRichPost(
		ctx,
		WithPostChat("x"),
		WithPostMarkdown("notes"),
		WithPostDocuments(t.TempDir()),
	); err == nil {
		t.Fatal("read error")
	}
	if got := escapeRichLabel(`a\b[c]_d*é$.txt`); got != `a\\b\[c\]\_d\*é\$\.txt` {
		t.Fatal(got)
	}
}
func TestTelegramClient_APIError(t *testing.T) {
	for _, tt := range []struct {
		status, code int
		body         string
		calls        int
	}{
		{400, 400, `{"ok":false,"error_code":400,"description":"bad Markdown"}`, 1},
		{401, 401, `{"ok":false,"error_code":401}`, 1},
		{402, 402, `{"ok":false,"error_code":402}`, 1},
		{403, 403, `{"ok":false,"error_code":403}`, 1},
		{404, 404, `{"ok":false,"error_code":404}`, 1},
		{409, 409, `{"ok":false,"error_code":409}`, 1},
		{408, 408, `{"ok":false,"error_code":408}`, 1},
		{200, 400, `{"ok":false,"error_code":400}`, 1},
		{400, 400, `invalid JSON`, 1},
		{500, 500, `invalid JSON`, 1},
		{503, 503, `{"ok":false,"error_code":400}`, 1},
		{200, 500, `{}`, 1},
		{429, 429, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`, 2},
		{403, 429, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`, 1},
		{503, 503, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`, 1},
		{429, 400, `{"error_code":400}`, 1},
		{429, 429, `{"ok":true,"result":{}}`, 1},
		{200, 429, `{"error_code":429}`, 1},
	} {
		t.Run(fmt.Sprintf("%d/%d/%s", tt.status, tt.code, tt.body), func(t *testing.T) {
			calls := 0
			var first time.Time
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls++
					if calls == 1 {
						first = time.Now()
						w.WriteHeader(tt.status)
						_, _ = io.WriteString(w, tt.body)
						return
					}
					if tt.status == 429 && time.Since(first) < time.Second {
						t.Error("ignored retry_after")
					}
					_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
				}),
			)
			defer server.Close()
			backoff := fastBackoff()
			if tt.status == 429 {
				backoff.MaxRetriesTime = time.Minute
			}
			c := telegramTestClient(t, server, backoff)
			err := c.SendRichPost(
				context.Background(),
				WithPostChat("-1001"),
				WithPostMarkdown("notes"),
			)
			if calls != tt.calls || (err != nil) != (tt.calls == 1) {
				t.Fatalf("calls %d err %v", calls, err)
			}
			if err != nil {
				var api *TelegramAPIError
				if !errors.As(err, &api) || api.Code != tt.code {
					t.Fatalf("%v", err)
				}
			}
		})
	}
}
func TestTelegramClient_TransportErrors(t *testing.T) {
	for _, tt := range []struct {
		name      string
		status    int
		body      io.Reader
		network   string
		permanent bool
		calls     int
	}{
		{"dial", 0, nil, "dial", false, 2},
		{"dial terminal", 0, nil, "dial", true, 2},
		{"network", 0, nil, "read", true, 1},
		{"read", 200, errorReader{}, "", true, 1},
		{"json", 200, strings.NewReader("invalid JSON"), "", true, 1},
		{"result", 200, strings.NewReader(`{"ok":true,"result":42}`), "", true, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			var diagnostic bytes.Buffer
			h := &http.Client{
				Transport: testRoundTrip(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 || tt.permanent {
						if tt.network != "" {
							return nil, &net.OpError{Op: tt.network, Net: "tcp",
								Err: fmt.Errorf("connection failed: %s", req.URL)}
						}
						return &http.Response{StatusCode: tt.status, Body: io.NopCloser(tt.body)}, nil
					}
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{}}`)),
					}, nil
				}),
			}
			c, err := NewTelegramClient(
				WithTelegramToken("123:secret"),
				WithTelegramHTTPClient(h),
				WithTelegramBackoff(fastBackoff()),
				WithTelegramStderr(&diagnostic),
			)
			if err != nil {
				t.Fatal(err)
			}
			err = c.SendRichPost(context.Background(), WithPostChat("x"),
				WithPostMarkdown("notes"))
			if (err != nil) != tt.permanent || (calls < 2) != (tt.calls == 1) {
				t.Fatalf("%d %v", calls, err)
			}
			if strings.Contains(diagnostic.String(), "123:secret") ||
				(err != nil && strings.Contains(err.Error(), "123:secret")) {
				t.Fatalf("bot token leaked: %s %v", &diagnostic, err)
			}
			if tt.network == "dial" &&
				!strings.Contains(diagnostic.String(), "[REDACTED]") {
				t.Fatalf("missing redacted transport diagnostics: %s", &diagnostic)
			}
		})
	}
	if _, err := NewTelegramClient(
		WithTelegramToken("token"),
		WithTelegramServerURL("http://["),
		WithTelegramBackoff(BackoffOptions{MaxRetriesTime: -1}),
		WithTelegramStderr(io.Discard),
	); err == nil {
		t.Fatal("request error")
	}
}
func TestTelegramRetryAfterDoesNotLeak(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		_ *http.Request) {
		calls++
		switch calls {
		case 1:
			w.WriteHeader(429)
			_, _ = io.WriteString(w,
				`{"ok":false,"error_code":429,"parameters":{"retry_after":10}}`)
		case 2:
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":429}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
		}
	}))
	defer server.Close()
	var pauses []time.Duration
	original := retryWait
	retryWait = func(_ context.Context, delay time.Duration) error {
		pauses = append(pauses, delay)
		return nil
	}
	t.Cleanup(func() { retryWait = original })
	backoff := fastBackoff()
	backoff.MaxRetriesTime = time.Minute
	c := telegramTestClient(t, server, backoff)
	err := c.SendRichPost(context.Background(), WithPostChat("x"),
		WithPostMarkdown("notes"))
	if err != nil || calls != 3 || len(pauses) != 2 ||
		pauses[0] != 10*time.Second+time.Millisecond || pauses[1] != time.Millisecond {
		t.Fatalf("retry_after leaked to unrelated errors: %v %d %v", err, calls, pauses)
	}
}
func TestTelegramRetryAfterOverBudget(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		_ *http.Request) {
		calls++
		w.WriteHeader(429)
		_, _ = io.WriteString(w,
			`{"ok":false,"error_code":429,"parameters":{"retry_after":3600}}`)
	}))
	defer server.Close()
	original := retryWait
	retryWait = func(context.Context, time.Duration) error {
		t.Fatal("pause exceeds the retry budget")
		return nil
	}
	t.Cleanup(func() { retryWait = original })
	c := telegramTestClient(t, server, fastBackoff())
	err := c.SendRichPost(context.Background(), WithPostChat("x"),
		WithPostMarkdown("notes"))
	var api *TelegramAPIError
	if !errors.As(err, &api) || api.Code != 429 || calls != 1 {
		t.Fatalf("over-budget retry_after: %v %d", err, calls)
	}
}
func TestTelegramRetryAfterCanceled(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(429)
			_, _ = io.WriteString(
				w,
				`{"ok":false,"error_code":429,"parameters":{"retry_after":10}}`,
			)
		}),
	)
	defer server.Close()
	backoff := fastBackoff()
	backoff.MaxRetriesTime = time.Minute
	c := telegramTestClient(t, server, backoff)
	deadline, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if err := c.SendRichPost(
		deadline,
		WithPostChat("x"),
		WithPostMarkdown("notes"),
	); !errors.Is(
		err,
		context.DeadlineExceeded,
	) {
		t.Fatalf("%v", err)
	}
}

func Test_telegramError_Error(t *testing.T) {
	type fields struct {
		cause error
		token string
	}
	tests := []struct {
		name   string
		fields fields
		want   string
	}{
		{
			name: "redacts all token occurrences",
			fields: fields{cause: errors.New("POST /bot123:secret: 123:secret failed"),
				token: "123:secret"},
			want: "POST /bot[REDACTED]: [REDACTED] failed",
		},
		{
			name:   "keeps diagnostics without token",
			fields: fields{cause: context.DeadlineExceeded, token: "123:secret"},
			want:   context.DeadlineExceeded.Error(),
		},
		{
			name: "redacts nested escapes and escapes control characters",
			fields: fields{cause: errors.New("/bot123%253Asecret\n/x"),
				token: "123:secret"},
			want: `/bot[REDACTED]\n/x`,
		},
		{
			name: "keeps a format character without forming the token",
			fields: fields{cause: errors.New("\u200b:secret"),
				token: "u200b:secret"},
			want: "\u200b:secret",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &telegramError{
				cause: tt.fields.cause,
				token: tt.fields.token,
			}
			if got := e.Error(); got != tt.want {
				t.Errorf("telegramError.Error() = %v, want %v", got, tt.want)
			}
			got := fmt.Sprintf("%v %+v %s %q %d %t %#v", e, e, e, e, e, e, e)
			if strings.Contains(got, tt.fields.token) {
				t.Errorf("formatting shows the token: %s", got)
			}
		})
	}
}

func Test_telegramError_Unwrap(t *testing.T) {
	type fields struct {
		cause error
		token string
	}
	tests := []struct {
		name    string
		fields  fields
		wantErr bool
		want    string
	}{
		{name: "hides a raw cause but keeps errors.Is",
			fields: fields{cause: context.Canceled}, wantErr: false},
		{name: "exposes the redacted API error", fields: fields{
			cause: fmt.Errorf("send: %w", &TelegramAPIError{Code: 400})}, wantErr: true},
		{name: "cleans an API error from a custom transport", fields: fields{
			cause: fmt.Errorf("send: %w", &TelegramAPIError{Code: 400,
				Description: "bad /bot123:secret\nx"}), token: "123:secret"},
			wantErr: true, want: `bad /bot[REDACTED]\nx`},
		{name: "redacts a token completed by an escape", fields: fields{
			cause: &TelegramAPIError{Code: 400, Description: "\x01:secret"},
			token: "1:secret"}, wantErr: true, want: `\x0[REDACTED]`},
		{name: "cuts a description that escapes make longer", fields: fields{
			cause: &TelegramAPIError{Code: 400, Description: strings.Repeat("\n", 5000)}},
			wantErr: true, want: strings.Repeat(`\n`, errorBodyLimit/2)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &telegramError{
				cause: tt.fields.cause,
				token: tt.fields.token,
			}
			if err := e.Unwrap(); (err != nil) != tt.wantErr {
				t.Errorf("telegramError.Unwrap() error = %v, wantErr %v", err, tt.wantErr)
			}
			var api *TelegramAPIError
			if errors.As(e, &api) && (api.Description != tt.want || api.Code != 400) {
				t.Errorf("API error is not cleaned: %#v", api)
			}
			if !errors.Is(e, tt.fields.cause) {
				t.Errorf("original error lost: %v", e)
			}
		})
	}
}
func Test_telegramHTTP_Do(t *testing.T) {
	original := responseStallTimeout
	responseStallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { responseStallTimeout = original })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		if r.URL.Path != "/stall" {
			_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":`)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()
	type fields struct {
		client *http.Client
	}
	type args struct {
		path string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    string
		wantErr string
	}{
		{name: "complete body", fields: fields{server.Client()}, args: args{"/ok"},
			want: `{"ok":true,"result":{}}`},
		{name: "stalled body", fields: fields{server.Client()}, args: args{"/stall"},
			wantErr: "read Telegram response: response stalled for 50ms"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &telegramHTTP{
				client: tt.fields.client,
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
				server.URL+tt.args.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := h.Do(req)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("telegramHTTP.Do() error = %v, wantErr %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("telegramHTTP.Do() error = %v", err)
			}
			data, err := io.ReadAll(got.Body)
			if err != nil || string(data) != tt.want {
				t.Errorf("telegramHTTP.Do() body = %q, error %v, want %q", data, err, tt.want)
			}
		})
	}
}
func TestTelegramClient_Redirect(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, custom := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d/custom %t", status, custom), func(t *testing.T) {
				var calls atomic.Int32
				release := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
					r *http.Request) {
					calls.Add(1)
					if r.URL.Path == "/next" {
						// A followed redirect ends here and fails the assertion below.
						_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
						return
					}
					w.Header().Set("Location", "/next")
					w.WriteHeader(status)
					switch status {
					case 301:
						_, _ = io.WriteString(w, strings.Repeat("x", telegramResponseLimit+1))
					case 302:
						w.(http.Flusher).Flush()
						select {
						case <-r.Context().Done():
						case <-release:
						case <-time.After(30 * time.Second):
						}
					default:
						_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
					}
				}))
				defer server.Close()
				// Runs first, so the stalled 302 handler lets Close finish.
				defer close(release)
				opts := []TelegramOption{
					WithTelegramToken("123:token"),
					WithTelegramServerURL(server.URL),
					WithTelegramBackoff(fastBackoff()),
					WithTelegramStderr(io.Discard),
				}
				if custom {
					opts = append(opts, WithTelegramHTTPClient(server.Client()))
				}
				c, err := NewTelegramClient(opts...)
				if err != nil {
					t.Fatal(err)
				}
				err = c.SendRichPost(context.Background(), WithPostChat("x"),
					WithPostMarkdown("notes"))
				var api *TelegramAPIError
				if !errors.As(err, &api) || api.Code != status || calls.Load() != 1 {
					t.Fatalf("redirect followed or retried: %v, %d calls", err, calls.Load())
				}
			})
		}
	}
}
func TestTelegramClient_RedirectLocation(t *testing.T) {
	for _, status := range []int{302, 307} {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
			_ *http.Request) {
			calls.Add(1)
			w.Header().Set("Location", "/next%")
			w.WriteHeader(status)
		}))
		// The caller's client keeps its fields, while the copy gets the default Transport.
		client := &http.Client{}
		c, err := NewTelegramClient(WithTelegramToken("123:token"),
			WithTelegramServerURL(server.URL), WithTelegramHTTPClient(client),
			WithTelegramBackoff(fastBackoff()), WithTelegramStderr(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		err = c.SendRichPost(context.Background(), WithPostChat("x"),
			WithPostMarkdown("notes"))
		server.Close()
		var api *TelegramAPIError
		if !errors.As(err, &api) || api.Code != status || calls.Load() != 1 ||
			client.Transport != nil || client.CheckRedirect != nil {
			t.Fatalf("malformed Location %d: %v, %d calls", status, err, calls.Load())
		}
	}
}
func TestTelegramClient_ResponseLimit(t *testing.T) {
	good := `{"ok":true,"result":{}}`
	for _, extra := range []int{0, 1} {
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
			_ *http.Request) {
			calls++
			padding := strings.Repeat(" ", telegramResponseLimit+extra-len(good))
			_, _ = io.WriteString(w, good+padding)
		}))
		c := telegramTestClient(t, server, fastBackoff())
		err := c.SendRichPost(context.Background(), WithPostChat("x"),
			WithPostMarkdown("notes"))
		server.Close()
		if calls != 1 || (err != nil) != (extra == 1) {
			t.Fatalf("limit + %d: %v, %d calls", extra, err, calls)
		}
	}
}
func TestTelegramClient_RedactedLog(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		_ *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"detail":"?url=/bot123%253Atoken"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	defer server.Close()
	var log bytes.Buffer
	c, err := NewTelegramClient(
		WithTelegramToken("123:token"),
		WithTelegramServerURL(server.URL),
		WithTelegramHTTPClient(server.Client()),
		WithTelegramBackoff(fastBackoff()),
		WithTelegramStderr(&log),
	)
	if err != nil {
		t.Fatal(err)
	}
	err = c.SendRichPost(context.Background(), WithPostChat("x"),
		WithPostMarkdown("notes"))
	if err != nil || calls != 2 || !strings.Contains(log.String(), "[REDACTED]") ||
		strings.Contains(log.String(), "%253Atoken") {
		t.Fatalf("%v %d %s", err, calls, &log)
	}
}
func TestTelegramClient_ErrorChain(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		_ *http.Request) {
		w.WriteHeader(400)
		_, _ = io.WriteString(w,
			`{"ok":false,"error_code":400,"description":"bad /bot123:token/x"}`)
	}))
	defer server.Close()
	err := telegramTestClient(t, server, fastBackoff()).SendRichPost(
		context.Background(), WithPostChat("x"), WithPostMarkdown("notes"))
	var api *TelegramAPIError
	if !errors.As(err, &api) || api.Description != "bad /bot[REDACTED]/x" {
		t.Fatalf("API error: %v", err)
	}
	h := &http.Client{Transport: testRoundTrip(func(*http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "read", Net: "tcp", Err: io.ErrUnexpectedEOF}
	})}
	c, err := NewTelegramClient(
		WithTelegramToken("123:token"),
		WithTelegramHTTPClient(h),
		WithTelegramBackoff(fastBackoff()),
		WithTelegramStderr(io.Discard),
	)
	if err != nil {
		t.Fatal(err)
	}
	err = c.SendRichPost(context.Background(), WithPostChat("x"),
		WithPostMarkdown("notes"))
	var raw *url.Error
	if errors.As(err, &raw) || !errors.Is(err, io.ErrUnexpectedEOF) ||
		strings.Contains(fmt.Sprintf("%v %+v %#v %q", err, err, err, err), "123:token") {
		t.Fatalf("transport error chain: %v", err)
	}
}
func TestTelegramClient_CanceledWait(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		_ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"ok":false,"error_code":429,`+
			`"description":"\u200b:secret","parameters":{"retry_after":5}}`)
	}))
	defer server.Close()
	// The budget fits retry_after, so the context ends the wait.
	backoff := fastBackoff()
	backoff.MaxRetriesTime = time.Minute
	c, err := NewTelegramClient(WithTelegramToken("u200b:secret"),
		WithTelegramServerURL(server.URL), WithTelegramHTTPClient(server.Client()),
		WithTelegramBackoff(backoff), WithTelegramStderr(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err = c.SendRichPost(ctx, WithPostChat("x"), WithPostMarkdown("notes"))
	got := fmt.Sprintf("%v %+v %s %q %#v", err, err, err, err, err)
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(got, "u200b:secret") {
		t.Fatalf("canceled wait shows the token: %s", got)
	}
}
func TestTelegramClient_ReadError(t *testing.T) {
	calls := 0
	transport := testRoundTrip(func(*http.Request) (*http.Response, error) {
		calls++
		// A logging body may report a dial error or an old rate limit, though the reply
		// has begun.
		body := io.MultiReader(strings.NewReader(`{"ok":`),
			iotest.ErrReader(fmt.Errorf("audit: %w, %w",
				&net.OpError{Op: "dial", Err: io.ErrUnexpectedEOF},
				&TelegramAPIError{Code: 429, rateLimited: true})))
		return &http.Response{StatusCode: 200, Header: http.Header{},
			Body: io.NopCloser(body)}, nil
	})
	c, err := NewTelegramClient(WithTelegramToken("123:token"),
		WithTelegramHTTPClient(&http.Client{Transport: transport}),
		WithTelegramBackoff(fastBackoff()), WithTelegramStderr(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	err = c.SendRichPost(context.Background(), WithPostChat("x"),
		WithPostMarkdown("notes"))
	if calls != 1 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read error retried: %v, %d calls", err, calls)
	}
}
func TestTelegramClient_DocumentGrows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(path, []byte("head"), 0o644); err != nil {
		t.Fatal(err)
	}
	original := telegramOpen
	t.Cleanup(func() { telegramOpen = original })
	telegramOpen = func(name string) (*os.File, int64, error) {
		file, size, err := original(name)
		// Appends after the size is taken, as a log being written would.
		f, openErr := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0)
		if openErr != nil {
			t.Error(openErr)
			return file, size, err
		}
		if _, writeErr := f.WriteString("tail"); writeErr != nil {
			t.Error(writeErr)
		}
		_ = f.Close()
		return file, size, err
	}
	var sent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = string(body)
		_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	defer server.Close()
	c := telegramTestClient(t, server, fastBackoff())
	err := c.SendRichPost(context.Background(), WithPostChat("x"),
		WithPostMarkdown("notes"), WithPostDocuments(path))
	if err != nil || !strings.Contains(sent, "head") || strings.Contains(sent, "headtail") {
		t.Fatalf("document grew in transit: %v, %q", err, sent)
	}
}
func TestTelegramClient_Documents(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	quoted := filepath.Join(dir, `q"\.bin`)
	binary := bytes.Repeat([]byte{0xff}, 70000)
	newline := filepath.Join(dir, "a\nb")
	invalid := filepath.Join(dir, "a\xffb")
	for path, data := range map[string][]byte{
		empty: nil, quoted: binary, newline: []byte("x"), invalid: []byte("x"),
	} {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	parts := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		calls++
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = r.MultipartForm.RemoveAll() }()
		parts["chat_id"] = r.FormValue("chat_id")
		for name := range r.MultipartForm.File {
			file, _, err := r.FormFile(name)
			if err != nil {
				t.Error(err)
				continue
			}
			data, _ := io.ReadAll(file)
			_ = file.Close()
			parts[name] = string(data)
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	defer server.Close()
	c := telegramTestClient(t, server, fastBackoff())
	send := func(chat string, paths ...string) error {
		done := make(chan error, 1)
		go func() {
			done <- c.SendRichPost(context.Background(), WithPostChat(chat),
				WithPostMarkdown("notes"), WithPostDocuments(paths...))
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(30 * time.Second):
			t.Fatal("sending a document blocked")
			return nil
		}
	}
	if err := send(" \t", empty); !errors.Is(err, ErrMissingOption) {
		t.Fatalf("blank chat: %v", err)
	}
	for _, path := range []string{fifo, "/proc/meminfo", newline, invalid} {
		if err := send("x", path); err == nil || strings.Contains(err.Error(), "\n") {
			t.Errorf("%q: %v", path, err)
		}
	}
	missing := filepath.Join(dir, "123:token", "missing")
	if err := send("x", missing); err == nil ||
		!strings.Contains(err.Error(), "[REDACTED]") ||
		strings.Contains(err.Error(), "123:token") {
		t.Errorf("document error leaks the token: %v", err)
	}
	if calls != 0 {
		t.Fatalf("invalid documents reached the server %d times", calls)
	}
	if err := send(" @channel ", empty, quoted); err != nil || calls != 1 ||
		parts["chat_id"] != "@channel" || parts["doc0-empty"] != "" ||
		parts[`doc1-q"\.bin`] != string(binary) || len(parts) != 3 {
		t.Fatalf("%v %d %q", err, calls, parts["chat_id"])
	}
}
func Test_redactTelegramToken(t *testing.T) {
	token := "123:secret"
	for _, encoded := range []string{
		"123%253Asecret", "123%25253asecret", "123%5Cu003Asecret", `123\u00253Asecret`,
		"123%253A%73ecret", "123%25%33%41secret", "123%3Asecret", "123%3asecret",
		`123\u003asecret`, `123\u003Asecret`,
	} {
		got := redactTelegramToken("proxy?url=/bot"+encoded, token)
		if strings.Contains(got, "secret") || !strings.Contains(got, "[REDACTED]") {
			t.Errorf("%s: %s", encoded, got)
		}
	}
	for _, n := range []int{1, 2, 4, 8} {
		for _, suffix := range []string{"u003A", "u003a"} {
			detail := "/bot123" + strings.Repeat(`\`, n) + suffix + "secret"
			if got := redactTelegramToken(detail, token); strings.Contains(got, "secret") {
				t.Errorf("%s: %s", detail, got)
			}
		}
	}
	for _, text := range []string{
		`x%GG %20 %FF \u0000 %25 / ü`, `other\file %20 / \u003A`, "no token",
	} {
		if got := redactTelegramToken(text, token); got != text {
			t.Errorf("%s changed to %s", text, got)
		}
	}
	got := redactTelegramToken("POST /bot123:secret: 123:secret failed", token)
	if got != "POST /bot[REDACTED]: [REDACTED] failed" {
		t.Error(got)
	}
	if got := redactTelegramToken("a plain b", "plain"); got != "a [REDACTED] b" {
		t.Error(got)
	}
	if got := redactTelegramToken("no token", ""); got != "no token" {
		t.Error(got)
	}
}
func Test_telegramHTTP_decode(t *testing.T) {
	const (
		success = iota
		invalid
		stop
		pause
	)
	limit := `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`
	type test struct {
		status int
		body   string
		want   int
		code   int
		delay  time.Duration
	}
	tests := []test{
		{200, `{"ok":true,"result":{}}`, success, 0, 0},
		{201, `{"ok":true,"result":{"message_id":"x","chat":1}}`, success, 0, 0},
		{200, "bad JSON", invalid, 0, 0},
		{200, `{"ok":true,"result":42}`, invalid, 0, 0},
		{200, `{"ok":true}`, invalid, 0, 0},
		{200, `{"ok":true,"result":null}`, invalid, 0, 0},
		{200, `{"ok":true,"result":[]}`, invalid, 0, 0},
		{400, `{"error_code":400,"description":"bad Markdown"}`, stop, 400, 0},
		{401, `{"error_code":401}`, stop, 401, 0},
		{200, `{"ok":false,"error_code":400}`, stop, 400, 0},
		{400, " invalid JSON ", stop, 400, 0},
		{500, "invalid JSON", stop, 500, 0},
		{503, `{"error_code":400}`, stop, 503, 0},
		{200, "{}", stop, 500, 0},
		{403, limit, stop, 429, 0},
		{503, limit, stop, 503, 0},
		{429, `{"error_code":400}`, stop, 400, 0},
		{429, `{"ok":true,"result":{}}`, stop, 429, 0},
		{200, `{"error_code":429}`, stop, 429, 0},
		{429, `{"error_code":-5}`, stop, 429, 0},
		{404, `{"error_code":0}`, stop, 404, 0},
		{400, `{"error_code":99999999999999999999}`, stop, math.MaxInt, 0},
		{429, limit, pause, 429, time.Second},
		{200, limit, pause, 429, time.Second},
	}
	for _, body := range []string{
		`"ok":true`, "{&quot;ok&quot;:true}", "{'ok':true}", `{\u0022ok\u0022:true}`,
		"<pre>{&#34;ok&#34;:true}</pre>", "{&amp;quot;ok&amp;quot;:true}",
		"{&#x27;result&#x27;:{}}", `{\x22error_code\x22:400}`,
		`<script>var msg = '{\"ok\":true}';</script>`, `"{\"ok\":true}"`,
		`trace: {\\\"result\\\":{}}`, `trace: {"result":`, `"result" : {}`,
		`"error_code":400`, `trace: {"id":7,"\u006fk":true} trailing`,
		`{"result":{"message_id":17}}`, `{"ok":true,"ok":false}`, `{"ok":true} trailing`,
		"\ufeff{\"ok\":true}", `[{"ok":true}]`, `gateway: {"error_code":400}`,
		`{"error_code":400,"error_code":429}`, `{"ok":true,"\u006fk":false}`,
		`{"a":{"b":[1]},"a":2}`,
	} {
		tests = append(tests, test{429, body, stop, 0, 0})
	}
	tests = append(tests,
		test{200, `{"ok":false,"error_code":400,"error_code":429}`, stop, 0, 0},
		test{200, `{"ok":false,"error_code":429,"result":{}}`, stop, 0, 0})
	for _, body := range []string{
		`Rate limited; trace: {"request_id":"abc"}`, `<script>let data = {"a":1};</script>`,
		`retry: {"note":"ok"}`, "<script>var s = {'result':'pending'};</script>",
		"{&quot;note&quot;:&quot;ok&quot;}", `<script>var c = {"result":"pending"};</script>`,
		`proxy: {"result":null,"ok":false}`, `"rate limited"`, "", "rate limited",
		"Too Many Requests [global]", "<style>body {display: none}</style>",
		`{"ok":false,"result":null}`, `{"\q":1} "\q": true`,
		`{"ok":false,"description":"\"ok\": true","data":[{"ok":true}]}`,
	} {
		tests = append(tests, test{429, body, pause, 429, 0})
	}
	big := strings.Repeat("9", 400)
	for _, raw := range []string{
		"1e400", "1E+400", "-1e400", "1e-400", "-" + big, big + ".5", "0." + big + "e500",
	} {
		body := strings.Replace(limit, ":1}", ":"+raw+"}", 1)
		tests = append(tests, test{200, body, pause, 429, 0}, test{429, body, pause, 429, 0},
			test{429, strings.Replace(body, "429", "400", 1), stop, 400, 0})
	}
	for _, raw := range []string{"1e+", "001.1", "-009", "1.1.1", "1e400e2"} {
		tests = append(tests,
			test{200, strings.Replace(limit, ":1}", ":"+raw+"}", 1), invalid, 0, 0})
	}
	for raw, delay := range map[string]time.Duration{
		"0": 0, "null": 0, "-1": 0, "1.5": 0, `"1"`: 0, "1e20": 0,
		"9223372036": 9223372036 * time.Second, "9223372037": math.MaxInt64,
		"18446744073709551616": math.MaxInt64, "18446744073709551616.5": 0,
		`"a\"99999999999999999999999999"`: 0,
	} {
		body := `{"parameters":{"retry_after":` + raw + `}}`
		tests = append(tests, test{429, body, pause, 429, delay})
	}
	h := &telegramHTTP{token: "123:secret"}
	for i, tt := range tests {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			resp, err := h.decode(&http.Response{StatusCode: tt.status}, []byte(tt.body))
			var api *TelegramAPIError
			switch {
			case tt.want == success:
				data, _ := io.ReadAll(resp.Body)
				if err != nil || string(data) != `{"ok":true,"result":{}}` {
					t.Fatalf("%d %s: %v %s", tt.status, tt.body, err, data)
				}
			case tt.want == invalid:
				if err == nil || errors.As(err, &api) {
					t.Fatalf("%d %s: %v", tt.status, tt.body, err)
				}
			case !errors.As(err, &api) || api.rateLimited != (tt.want == pause) ||
				(tt.code != 0 && api.Code != tt.code) || api.retryAfter != tt.delay:
				t.Fatalf("%d %s: %#v", tt.status, tt.body, err)
			}
		})
	}
}
func Test_telegramHTTP_decodeDescription(t *testing.T) {
	h := &telegramHTTP{token: "123:secret"}
	message := "123:secretx" + strings.Repeat("é", errorBodyLimit)
	body, err := json.Marshal(map[string]string{"description": message})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.decode(&http.Response{StatusCode: 400}, body)
	var api *TelegramAPIError
	if !errors.As(err, &api) || !strings.HasPrefix(api.Description, "[REDACTED]x") ||
		len(api.Description) > errorBodyLimit || !utf8.ValidString(api.Description) {
		t.Fatalf("%v", err)
	}
	_, err = h.decode(&http.Response{StatusCode: 400},
		[]byte(`{"description":"a\nb\u001b"}`))
	if !errors.As(err, &api) || api.Description != `a\nb\x1b` {
		t.Fatalf("control characters in the description: %v", err)
	}
	_, err = h.decode(&http.Response{StatusCode: 429},
		[]byte("POST /bot123%3Asecret/sendRichMessage \xff"))
	if !errors.As(err, &api) || !api.rateLimited || strings.Contains(api.Description,
		"secret") || !strings.Contains(api.Description, "[REDACTED]") ||
		!utf8.ValidString(api.Description) {
		t.Fatalf("%v", err)
	}
}
