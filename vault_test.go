// Package ci is documented in doc.go.
// cspell:ignore hashicorp cleanhttp retryablehttp mapstructure hcl kubernetes nolint
package ci

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewVaultClient(t *testing.T) {
	type args struct {
		opts VaultOptions
	}
	tests := []struct {
		name    string
		args    args
		want    *VaultClient
		wantErr bool
	}{
		{
			name:    "missing address",
			args:    args{opts: VaultOptions{Token: "tok"}},
			wantErr: true,
		},
		{
			name: "missing token",
			args: args{opts: VaultOptions{
				Address: "http://vault:8200", // DevSkim: ignore DS137138
			}},
			wantErr: true,
		},
		{
			name:    "unparsable address",
			args:    args{opts: VaultOptions{Address: "://bad", Token: "tok"}},
			wantErr: true,
		},
		{
			name:    "relative address",
			args:    args{opts: VaultOptions{Address: "vault:8200", Token: "tok"}},
			wantErr: true,
		},
		{
			name:    "blank token",
			args:    args{opts: VaultOptions{Address: "https://vault", Token: " \t\n"}},
			wantErr: true,
		},
		{
			name:    "token with a line break inside",
			args:    args{opts: VaultOptions{Address: "https://vault", Token: "a\nb"}},
			wantErr: true,
		},
		{
			name:    "token with DEL inside",
			args:    args{opts: VaultOptions{Address: "https://vault", Token: "a\x7fb"}},
			wantErr: true,
		},
		{
			name:    "other scheme",
			args:    args{opts: VaultOptions{Address: "ftp://vault", Token: "tok"}},
			wantErr: true,
		},
		{
			name: "credentials in the address",
			args: args{opts: VaultOptions{Address: "https://user:pass@vault",
				Token: "tok"}},
			wantErr: true,
		},
		{
			name:    "query in the address",
			args:    args{opts: VaultOptions{Address: "https://vault/?a=b", Token: "tok"}},
			wantErr: true,
		},
		{
			name:    "empty fragment in the address",
			args:    args{opts: VaultOptions{Address: "https://vault/#", Token: "tok"}},
			wantErr: true,
		},
		{
			name:    "no host after the slashes",
			args:    args{opts: VaultOptions{Address: "https:///vault", Token: "tok"}},
			wantErr: true,
		},
		{
			name: "no slashes before the host",
			args: args{opts: VaultOptions{
				Address: "http:/gw/vault", // DevSkim: ignore DS137138
				Token:   "tok",
			}},
			wantErr: true,
		},
		{
			name:    "backslashes before the host",
			args:    args{opts: VaultOptions{Address: `https:\\gw`, Token: "tok"}},
			wantErr: true,
		},
		{
			name:    "empty host",
			args:    args{opts: VaultOptions{Address: "https://", Token: "tok"}},
			wantErr: true,
		},
		{
			name:    "tab in the address",
			args:    args{opts: VaultOptions{Address: "https://va\tult", Token: "tok"}},
			wantErr: true,
		},
		{
			name:    "space and backslash in the path",
			args:    args{opts: VaultOptions{Address: `https://v/a b\c`, Token: "tok"}},
			wantErr: true,
		},
		{
			name: "path prefix, capital scheme, trimmed token and retry settings",
			args: args{opts: VaultOptions{
				Address:        "HTTPS://vault:8200/base/",
				Token:          " s.tok\n",
				BackoffOptions: BackoffOptions{MaxRetriesTime: -1},
				Stderr:         io.Discard,
			}},
			want: &VaultClient{
				baseURL:    mustParseURL(t, "https://vault:8200/base/"),
				token:      "s.tok",
				httpClient: &http.Client{Timeout: 30 * time.Second},
				backoff:    BackoffOptions{MaxRetriesTime: -1},
				stderr:     io.Discard,
			},
		},
		{
			name: "valid options with default timeout",
			args: args{opts: VaultOptions{
				Address: "http://example.com:8200", // DevSkim: ignore DS137138
				Token:   "tok",
			}},
			want: &VaultClient{
				baseURL: mustParseURL(t,
					"http://example.com:8200"), // DevSkim: ignore DS137138
				token:      "tok",
				httpClient: &http.Client{Timeout: 30 * time.Second},
			},
		},
		{
			name: "valid options with custom timeout",
			args: args{opts: VaultOptions{
				Address:     "http://example.com:8200", // DevSkim: ignore DS137138
				Token:       "tok",
				HTTPTimeout: 5 * time.Second,
			}},
			want: &VaultClient{
				baseURL: mustParseURL(t,
					"http://example.com:8200"), // DevSkim: ignore DS137138
				token:      "tok",
				httpClient: &http.Client{Timeout: 5 * time.Second},
			},
		},
		{
			name: "custom HTTPClient overrides HTTPTimeout",
			args: args{opts: VaultOptions{
				Address:     "http://example.com:8200", // DevSkim: ignore DS137138
				Token:       "tok",
				HTTPTimeout: 5 * time.Second,
				HTTPClient:  &http.Client{Timeout: 7 * time.Second},
			}},
			want: &VaultClient{
				baseURL: mustParseURL(t,
					"http://example.com:8200"), // DevSkim: ignore DS137138
				token:      "tok",
				httpClient: &http.Client{Timeout: 7 * time.Second},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewVaultClient(tt.args.opts)
			if (err != nil) != tt.wantErr {
				t.Fatalf("NewVaultClient() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				// The address may carry a password.
				if addr := tt.args.opts.Address; addr != "" &&
					strings.Contains(err.Error(), addr) {
					t.Errorf("NewVaultClient() error %q quotes the address", err)
				}
				return
			}
			if got.baseURL.String() != tt.want.baseURL.String() || got.token != tt.want.token ||
				got.backoff != tt.want.backoff || got.stderr != tt.want.stderr {
				t.Errorf("NewVaultClient() = %+v, want %+v", got, tt.want)
			}
			if got.httpClient.Timeout != tt.want.httpClient.Timeout {
				t.Errorf("NewVaultClient() timeout = %v, want %v",
					got.httpClient.Timeout, tt.want.httpClient.Timeout)
			}
			if custom := tt.args.opts.HTTPClient; custom != nil && got.httpClient != custom {
				t.Errorf("NewVaultClient() replaced the custom HTTPClient")
			}
			// The shared API client drops the token on a redirect to another origin.
			if tt.args.opts.HTTPClient == nil && got.httpClient.CheckRedirect == nil {
				t.Errorf("NewVaultClient() default client is not the shared API client")
			}
		})
	}
}

func TestParseVaultKVv2Path(t *testing.T) {
	type args struct {
		raw string
	}
	tests := []struct {
		name        string
		args        args
		want        VaultSecretRef
		wantErr     bool
		wantErrText string
	}{
		{
			name:        "empty path",
			args:        args{raw: ""},
			wantErr:     true,
			wantErrText: `secret path "" is empty`,
		},
		{
			name:        "only slashes",
			args:        args{raw: "///"},
			wantErr:     true,
			wantErrText: `secret path "///" is empty`,
		},
		{
			name:        "empty segment",
			args:        args{raw: "secret//key"},
			wantErr:     true,
			wantErrText: `secret path "secret//key" contains empty segment`,
		},
		{
			name:        "single segment",
			args:        args{raw: "secret"},
			wantErr:     true,
			wantErrText: `secret path "secret" must contain at least <mount>/<key>`,
		},
		{
			name: "mount and key only",
			args: args{raw: "secret/key"},
			want: VaultSecretRef{Mount: "secret", Key: "key"},
		},
		{
			name: "mount path and key",
			args: args{raw: "secret/foo/bar/key"},
			want: VaultSecretRef{Mount: "secret", Path: "foo/bar", Key: "key"},
		},
		{
			name: "leading and trailing slashes trimmed",
			args: args{raw: "/secret/foo/key/"},
			want: VaultSecretRef{Mount: "secret", Path: "foo", Key: "key"},
		},
		{
			name: "a dot is a valid key",
			args: args{raw: "secret/foo/."},
			want: VaultSecretRef{Mount: "secret", Path: "foo", Key: "."},
		},
		{
			name:        "parent segment in the path",
			args:        args{raw: "secret/../key"},
			wantErr:     true,
			wantErrText: `secret path "secret/../key": bad path ".."`,
		},
		{
			name:        "current segment inside the path",
			args:        args{raw: "secret/a/./key"},
			wantErr:     true,
			wantErrText: `secret path "secret/a/./key": bad path "a/."`,
		},
		{
			name:        "parent segment as the mount",
			args:        args{raw: "../sys/key"},
			wantErr:     true,
			wantErrText: `secret path "../sys/key": bad mount ".."`,
		},
		{
			name:        "tab in a path segment",
			args:        args{raw: "secret/a\tb/key"},
			wantErr:     true,
			wantErrText: `secret path "secret/a\tb/key": bad path "a\tb"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseVaultKVv2Path(tt.args.raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseVaultKVv2Path() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if tt.wantErrText != "" && err.Error() != tt.wantErrText {
					t.Errorf("ParseVaultKVv2Path() error = %q, want %q", err, tt.wantErrText)
				}
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseVaultKVv2Path() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVaultClient_ReadVaultKVv2(t *testing.T) {
	tests := []struct {
		name         string
		ref          VaultSecretRef
		token        string
		handler      http.HandlerFunc
		want         string
		wantErr      bool
		wantErrText  string
		wantRepeated bool
	}{
		{
			name:  "success",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Path; got != "/v1/secret/data/foo" {
					t.Errorf("unexpected path: %q", got)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer s.token" {
					t.Errorf("bad Authorization: %q", got)
				}
				if got := r.Header.Get("X-Vault-Token"); got != "" {
					t.Errorf("unexpected X-Vault-Token: %q", got)
				}
				if got := r.Header.Get("Accept"); got != "application/json" {
					t.Errorf("bad Accept: %q", got)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"password": "hunter2"},
					},
				})
			},
			want: "hunter2",
		},
		{
			name:  "token with surrounding white space",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: " s.token\n",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Authorization"); got != "Bearer s.token" {
					t.Errorf("bad Authorization: %q", got)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"password": "hunter2"},
					},
				})
			},
			want: "hunter2",
		},
		{
			name:  "mount without path",
			ref:   VaultSecretRef{Mount: "secret", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Path; got != "/v1/secret/data" {
					t.Errorf("unexpected path: %q", got)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"password": "hunter2"},
					},
				})
			},
			want: "hunter2",
		},
		{
			name:  "not found",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			},
			wantErr:     true,
			wantErrText: "vault secret secret/foo not found",
		},
		{
			name:  "not found without path omits trailing slash",
			ref:   VaultSecretRef{Mount: "secret", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			},
			wantErr:     true,
			wantErrText: "vault secret secret not found",
		},
		{
			name:  "non 2xx status",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("boom"))
			},
			wantErr:      true,
			wantErrText:  "vault returned 500 for secret/foo: boom",
			wantRepeated: true,
		},
		{
			name:  "bad json",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("not-json"))
			},
			wantErr:      true,
			wantRepeated: true,
		},
		{
			name:  "error body is cut at 8192 bytes",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write(bytes.Repeat([]byte("a"), 9000))
			},
			wantErr:     true,
			wantErrText: "vault returned 400 for secret/foo: " + strings.Repeat("a", 8192),
		},
		{
			name:  "null data",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"data":{"data":null}}`))
			},
			wantErr:     true,
			wantErrText: "vault secret secret/foo has no data",
		},
		{
			name:  "no data object",
			ref:   VaultSecretRef{Mount: "secret", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"data":[]}`))
			},
			wantErr:     true,
			wantErrText: "vault secret secret has no data",
		},
		{
			name:  "answer is not an object",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`[]`))
			},
			wantErr:     true,
			wantErrText: "vault secret secret/foo has no data",
		},
		{
			name:  "missing key",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"other": "value"},
					},
				})
			},
			wantErr:     true,
			wantErrText: `vault secret secret/foo has no key "password"`,
		},
		{
			name:  "missing key without path omits trailing slash",
			ref:   VaultSecretRef{Mount: "secret", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"other": "value"},
					},
				})
			},
			wantErr:     true,
			wantErrText: `vault secret secret has no key "password"`,
		},
		{
			name:  "non string value",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"password": 42},
					},
				})
			},
			wantErr:     true,
			wantErrText: `vault secret secret/foo key "password" is float64, want string`,
		},
		{
			name:  "non string value without path omits trailing slash",
			ref:   VaultSecretRef{Mount: "secret", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"password": 42},
					},
				})
			},
			wantErr:     true,
			wantErrText: `vault secret secret key "password" is float64, want string`,
		},
		{
			name:  "empty value",
			ref:   VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"password": ""},
					},
				})
			},
			wantErr:     true,
			wantErrText: `vault secret secret/foo key "password" is empty`,
		},
		{
			name:  "empty value without path omits trailing slash",
			ref:   VaultSecretRef{Mount: "secret", Key: "password"},
			token: "s.token",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data": map[string]any{"password": ""},
					},
				})
			},
			wantErr:     true,
			wantErrText: `vault secret secret key "password" is empty`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				r *http.Request) {
				requests.Add(1)
				tt.handler(w, r)
			}))
			defer srv.Close()
			c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: tt.token,
				BackoffOptions: fastBackoff(), Stderr: io.Discard})
			if err != nil {
				t.Fatalf("NewVaultClient() error = %v", err)
			}
			got, err := c.ReadVaultKVv2(context.Background(), tt.ref)
			if (err != nil) != tt.wantErr {
				t.Fatalf("VaultClient.ReadVaultKVv2() error = %v, wantErr %v", err, tt.wantErr)
			}
			if n := requests.Load(); (n > 1) != tt.wantRepeated {
				t.Errorf("VaultClient.ReadVaultKVv2() sent %d requests, repeated %v", n,
					tt.wantRepeated)
			}
			if tt.wantErr {
				if tt.wantErrText != "" && err.Error() != tt.wantErrText {
					t.Errorf("VaultClient.ReadVaultKVv2() error = %q, want %q",
						err.Error(), tt.wantErrText)
				}
				return
			}
			if got != tt.want {
				t.Errorf("VaultClient.ReadVaultKVv2() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVaultClient_ReadVaultKVv2NilContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter,
		_ *http.Request) {
	}))
	defer srv.Close()
	c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: "tok"})
	if err != nil {
		t.Fatalf("NewVaultClient() error = %v", err)
	}
	ref := VaultSecretRef{Mount: "secret", Key: "k"}
	var nilCtx context.Context //nolint:staticcheck
	if _, err := c.ReadVaultKVv2(nilCtx, ref); err == nil {
		t.Errorf("expected error for nil context, got nil")
	}
}

func TestVaultClient_ReadVaultKVv2ConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter,
		_ *http.Request) {
	}))
	var stderr bytes.Buffer
	c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: "tok",
		BackoffOptions: fastBackoff(), Stderr: &stderr})
	if err != nil {
		t.Fatalf("NewVaultClient() error = %v", err)
	}
	srv.Close()
	if _, err := c.ReadVaultKVv2(context.Background(),
		VaultSecretRef{Mount: "secret", Key: "k"}); err == nil {
		t.Errorf("expected error for closed server, got nil")
	}
	// A network failure is retried, so the first one leaves a warning.
	want := "==> vault read secret failed: vault request: "
	if !strings.HasPrefix(stderr.String(), want) {
		t.Errorf("retry log = %q, want prefix %q", stderr.String(), want)
	}
}

func TestVaultClient_ReadVaultKVv2BodyReadError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") // DevSkim: ignore DS162092
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	defer ln.Close()
	// Every attempt gets the same truncated answer, so the retries end the same way.
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			_, _ = conn.Write([]byte(
				"HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nshort",
			))
			_ = conn.Close()
		}
	}()
	var stderr bytes.Buffer
	c, err := NewVaultClient(VaultOptions{Address: "http://" + ln.Addr().String(),
		Token: "tok", BackoffOptions: fastBackoff(), Stderr: &stderr})
	if err != nil {
		t.Fatalf("NewVaultClient() error = %v", err)
	}
	if _, err := c.ReadVaultKVv2(context.Background(),
		VaultSecretRef{Mount: "secret", Key: "k"}); err == nil {
		t.Errorf("expected error for truncated body, got nil")
	}
	// A broken body of a successful answer is retried like a network failure.
	want := "==> vault read secret failed: read vault response: "
	if !strings.HasPrefix(stderr.String(), want) {
		t.Errorf("retry log = %q, want prefix %q", stderr.String(), want)
	}
}

func TestVaultClient_ReadVaultKVv2ContextCanceled(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()
	c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: "tok"})
	if err != nil {
		t.Fatalf("NewVaultClient() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.ReadVaultKVv2(ctx, VaultSecretRef{Mount: "secret",
		Key: "k"}); err == nil {
		t.Errorf("expected error for canceled context, got nil")
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("canceled context sent %d requests", n)
	}
}

func Test_vaultSecretPath(t *testing.T) {
	type args struct {
		ref VaultSecretRef
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "with path",
			args: args{ref: VaultSecretRef{Mount: "secret", Path: "foo/bar", Key: "k"}},
			want: "secret/foo/bar",
		},
		{
			name: "without path",
			args: args{ref: VaultSecretRef{Mount: "secret", Key: "k"}},
			want: "secret",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := vaultSecretPath(tt.args.ref); got != tt.want {
				t.Errorf("vaultSecretPath() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_vaultEndpoint(t *testing.T) {
	type args struct {
		base string
		ref  VaultSecretRef
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "with path",
			args: args{base: "https://vault:8200",
				ref: VaultSecretRef{Mount: "secret", Path: "foo/bar", Key: "k"}},
			want: "https://vault:8200/v1/secret/data/foo/bar",
		},
		{
			name: "without path",
			args: args{base: "https://vault:8200/",
				ref: VaultSecretRef{Mount: "secret", Key: "k"}},
			want: "https://vault:8200/v1/secret/data",
		},
		{
			name: "address path is kept and segments are escaped",
			args: args{base: "https://gw/my%20vault/",
				ref: VaultSecretRef{Mount: "kv", Path: "a b/c?d/e%f", Key: "k"}},
			want: "https://gw/my%20vault/v1/kv/data/a%20b/c%3Fd/e%25f",
		},
		{
			name: "escaped final slash of the address stays",
			args: args{base: "https://gw/proxy%2F",
				ref: VaultSecretRef{Mount: "kv", Key: "k"}},
			want: "https://gw/proxy%2F/v1/kv/data",
		},
		{
			name: "raw UTF-8 keeps the escaped final slash",
			args: args{base: "https://gw/é%2F",
				ref: VaultSecretRef{Mount: "kv", Key: "k"}},
			want: "https://gw/%C3%A9%2F/v1/kv/data",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := vaultEndpoint(mustParseURL(t, tt.args.base), tt.args.ref)
			if got != tt.want {
				t.Errorf("vaultEndpoint() = %v, want %v", got, tt.want)
			}
		})
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return parsed
}

const vaultSecretJSON = `{"data":{"data":{"password":"hunter2"}}}`

var vaultFooRef = VaultSecretRef{Mount: "secret", Path: "foo", Key: "password"}

// pauseBackoff leaves room for a one-second server pause after a 1ms backoff.
func pauseBackoff() BackoffOptions {
	return BackoffOptions{
		MaxRetriesTime: 5 * time.Second,
		BackoffInitial: time.Millisecond,
		BackoffStep:    time.Millisecond,
		BackoffCap:     time.Millisecond,
	}
}

// oneRetry allows exactly one repeat after a 1ms backoff.
func oneRetry() BackoffOptions {
	return BackoffOptions{
		MaxRetriesTime: time.Millisecond,
		BackoffInitial: time.Millisecond,
		BackoffStep:    time.Millisecond,
		BackoffCap:     time.Millisecond,
	}
}

// rawVaultServer answers connection n with answers[n], repeating the last answer,
// and counts the connections.
func rawVaultServer(t *testing.T, answers ...string) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") // DevSkim: ignore DS162092
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var conns atomic.Int32
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			n := int(conns.Add(1)) - 1
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			_, _ = conn.Write([]byte(answers[min(n, len(answers)-1)]))
			_ = conn.Close()
		}
	}()
	return "http://" + ln.Addr().String(), &conns // DevSkim: ignore DS137138
}

func TestVaultClient_ReadVaultKVv2InvalidRef(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter,
		_ *http.Request) {
		requests.Add(1)
	}))
	defer srv.Close()
	// A reference that slips through must fail fast, not retry for the default budget.
	c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: "tok",
		BackoffOptions: fastBackoff(), Stderr: io.Discard})
	if err != nil {
		t.Fatalf("NewVaultClient() error = %v", err)
	}
	tests := []struct {
		name string
		ref  VaultSecretRef
		want string
	}{
		{"parent mount", VaultSecretRef{Mount: "..", Key: "k"},
			`invalid vault secret: bad mount ".."`},
		{"empty mount", VaultSecretRef{Key: "k"}, `invalid vault secret: bad mount ""`},
		{"slash in the mount", VaultSecretRef{Mount: "a/b", Key: "k"},
			`invalid vault secret: bad mount "a/b"`},
		{"parent segment in the path", VaultSecretRef{Mount: "secret", Path: "a/..", Key: "k"},
			`invalid vault secret: bad path "a/.."`},
		{"empty path segment", VaultSecretRef{Mount: "secret", Path: "a//b", Key: "k"},
			`invalid vault secret: bad path "a//b"`},
		{"line feed in the path", VaultSecretRef{Mount: "secret", Path: "a\nb", Key: "k"},
			`invalid vault secret: bad path "a\nb"`},
		{"empty key", VaultSecretRef{Mount: "secret", Path: "a"},
			"invalid vault secret: empty key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.ReadVaultKVv2(context.Background(), tt.ref)
			if err == nil || err.Error() != tt.want {
				t.Errorf("VaultClient.ReadVaultKVv2() error = %v, want %q", err, tt.want)
			}
		})
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("invalid references sent %d requests", n)
	}
}

func TestVaultClient_ReadVaultKVv2AddressPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		if got := r.URL.EscapedPath(); got != "/vault/v1/secret/data/a%20b" {
			t.Errorf("unexpected path: %q", got)
		}
		_, _ = w.Write([]byte(vaultSecretJSON))
	}))
	defer srv.Close()
	c, err := NewVaultClient(VaultOptions{Address: srv.URL + "/vault/", Token: "tok"})
	if err != nil {
		t.Fatalf("NewVaultClient() error = %v", err)
	}
	got, err := c.ReadVaultKVv2(context.Background(),
		VaultSecretRef{Mount: "secret", Path: "a b", Key: "password"})
	if err != nil || got != "hunter2" {
		t.Errorf("VaultClient.ReadVaultKVv2() = %q, %v, want hunter2", got, err)
	}
}

func TestVaultClient_ReadVaultKVv2Statuses(t *testing.T) {
	tests := []struct {
		status   int
		repeated bool
	}{
		{300, false}, {400, false}, {401, false}, {403, false}, {405, false},
		{499, false}, {600, false}, {999, false},
		{408, true}, {429, true}, {500, true}, {503, true}, {599, true},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				_ *http.Request) {
				requests.Add(1)
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte("x"))
			}))
			defer srv.Close()
			c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: "tok",
				BackoffOptions: fastBackoff(), Stderr: io.Discard})
			if err != nil {
				t.Fatalf("NewVaultClient() error = %v", err)
			}
			_, err = c.ReadVaultKVv2(context.Background(), vaultFooRef)
			want := fmt.Sprintf("vault returned %d for secret/foo: x", tt.status)
			if err == nil || err.Error() != want {
				t.Errorf("VaultClient.ReadVaultKVv2() error = %v, want %q", err, want)
			}
			if n := requests.Load(); (n > 1) != tt.repeated {
				t.Errorf("status %d sent %d requests, repeated %v", tt.status, n, tt.repeated)
			}
		})
	}
}

func TestVaultClient_ReadVaultKVv2Retries(t *testing.T) {
	tests := []struct {
		name         string
		customClient bool
		backoff      BackoffOptions
		want         string
		wantErr      string
		wantRequests int32
		wantLog      string
	}{
		{
			name:         "default client",
			backoff:      fastBackoff(),
			want:         "hunter2",
			wantRequests: 2,
			wantLog: "==> vault read secret/foo failed: vault returned 503 for secret/foo: " +
				"busy, sleep 1ms, elapsed 0s of 10ms\n",
		},
		{
			name:         "custom client",
			customClient: true,
			backoff:      fastBackoff(),
			want:         "hunter2",
			wantRequests: 2,
			wantLog: "==> vault read secret/foo failed: vault returned 503 for secret/foo: " +
				"busy, sleep 1ms, elapsed 0s of 10ms\n",
		},
		{
			name:         "negative budget disables retries",
			backoff:      BackoffOptions{MaxRetriesTime: -1},
			wantErr:      "vault returned 503 for secret/foo: busy",
			wantRequests: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				_ *http.Request) {
				if requests.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte("busy"))
					return
				}
				_, _ = w.Write([]byte(vaultSecretJSON))
			}))
			defer srv.Close()
			var stderr bytes.Buffer
			opts := VaultOptions{Address: srv.URL, Token: "tok", BackoffOptions: tt.backoff,
				Stderr: &stderr}
			if tt.customClient {
				opts.HTTPClient = srv.Client()
			}
			c, err := NewVaultClient(opts)
			if err != nil {
				t.Fatalf("NewVaultClient() error = %v", err)
			}
			got, err := c.ReadVaultKVv2(context.Background(), vaultFooRef)
			if got != tt.want || (err == nil) != (tt.wantErr == "") ||
				(err != nil && err.Error() != tt.wantErr) {
				t.Errorf("VaultClient.ReadVaultKVv2() = %q, %v, want %q, %q", got, err,
					tt.want, tt.wantErr)
			}
			if n := requests.Load(); n != tt.wantRequests {
				t.Errorf("sent %d requests, want %d", n, tt.wantRequests)
			}
			if got := stderr.String(); got != tt.wantLog {
				t.Errorf("retry log = %q, want %q", got, tt.wantLog)
			}
		})
	}
}

// recordRetryWaits makes the waits of Retry instant and returns the asked delays.
func recordRetryWaits(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	saved := retryWait
	retryWait = func(_ context.Context, delay time.Duration) error {
		waits = append(waits, delay)
		return nil
	}
	t.Cleanup(func() { retryWait = saved })
	return &waits
}

func TestVaultClient_ReadVaultKVv2RetryAfter(t *testing.T) {
	fixed := time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC)
	saved := vaultNow
	vaultNow = func() time.Time { return fixed }
	t.Cleanup(func() { vaultNow = saved })
	waits := recordRetryWaits(t)
	tests := []struct {
		name   string
		status int
		header string
	}{
		{"seconds", http.StatusTooManyRequests, "1"},
		{"HTTP date", http.StatusServiceUnavailable,
			fixed.Add(time.Second).Format(http.TimeFormat)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			*waits = nil
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				_ *http.Request) {
				if requests.Add(1) == 1 {
					w.Header().Set("Retry-After", tt.header)
					w.WriteHeader(tt.status)
					return
				}
				_, _ = w.Write([]byte(vaultSecretJSON))
			}))
			defer srv.Close()
			var stderr bytes.Buffer
			c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: "tok",
				BackoffOptions: pauseBackoff(), Stderr: &stderr})
			if err != nil {
				t.Fatalf("NewVaultClient() error = %v", err)
			}
			got, err := c.ReadVaultKVv2(context.Background(), vaultFooRef)
			if err != nil || got != "hunter2" {
				t.Fatalf("VaultClient.ReadVaultKVv2() = %q, %v, want hunter2", got, err)
			}
			if n := requests.Load(); n != 2 {
				t.Errorf("sent %d requests, want 2", n)
			}
			logged := stderr.String()
			if !strings.Contains(logged, ", sleep 1.001s, elapsed 0s of 5s\n") {
				t.Errorf("retry log = %q, want a 1.001s sleep", logged)
			}
			if !reflect.DeepEqual(*waits, []time.Duration{1001 * time.Millisecond}) {
				t.Errorf("retry waits = %v, want [1.001s]", *waits)
			}
		})
	}
}

func TestVaultClient_ReadVaultKVv2BrokenErrorBody(t *testing.T) {
	ok := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s",
		len(vaultSecretJSON), vaultSecretJSON)
	tests := []struct {
		name      string
		answers   []string
		backoff   BackoffOptions
		want      string
		wantErr   string
		repeated  bool
		wantSleep string
	}{
		{
			name: "404 stops without reading the body",
			answers: []string{"HTTP/1.1 404 Not Found\r\nContent-Length: 100\r\n\r\n" +
				"short"},
			backoff: fastBackoff(),
			wantErr: "vault secret secret/foo not found",
		},
		{
			name:    "403 is not repeated",
			answers: []string{"HTTP/1.1 403 Forbidden\r\nContent-Length: 100\r\n\r\nshort"},
			backoff: fastBackoff(),
			wantErr: "read vault error: ",
		},
		{
			name:     "500 is repeated",
			answers:  []string{"HTTP/1.1 500 Oops\r\nContent-Length: 100\r\n\r\nshort"},
			backoff:  fastBackoff(),
			wantErr:  "read vault error: ",
			repeated: true,
		},
		{
			name: "429 keeps its Retry-After",
			answers: []string{"HTTP/1.1 429 Slow down\r\nRetry-After: 1\r\n" +
				"Content-Length: 100\r\n\r\nshort", ok},
			backoff:   pauseBackoff(),
			want:      "hunter2",
			repeated:  true,
			wantSleep: ", sleep 1.001s, elapsed 0s of 5s\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wantSleep != "" {
				recordRetryWaits(t)
			}
			addr, conns := rawVaultServer(t, tt.answers...)
			var stderr bytes.Buffer
			c, err := NewVaultClient(VaultOptions{Address: addr, Token: "tok",
				BackoffOptions: tt.backoff, Stderr: &stderr})
			if err != nil {
				t.Fatalf("NewVaultClient() error = %v", err)
			}
			got, err := c.ReadVaultKVv2(context.Background(), vaultFooRef)
			if got != tt.want || (err == nil) != (tt.wantErr == "") ||
				(err != nil && !strings.HasPrefix(err.Error(), tt.wantErr)) {
				t.Errorf("VaultClient.ReadVaultKVv2() = %q, %v, want %q, %q", got, err,
					tt.want, tt.wantErr)
			}
			if n := conns.Load(); (n > 1) != tt.repeated {
				t.Errorf("sent %d requests, repeated %v", n, tt.repeated)
			}
			if tt.wantSleep != "" && !strings.Contains(stderr.String(), tt.wantSleep) {
				t.Errorf("retry log = %q, want %q", stderr.String(), tt.wantSleep)
			}
		})
	}
}

func TestVaultClient_ReadVaultKVv2HangingBody(t *testing.T) {
	savedStall, savedRead := responseStallTimeout, responseReadTimeout
	// Without the attempt timeout the slow body ends at this limit, not in minutes.
	responseReadTimeout = 2 * time.Second
	t.Cleanup(func() { responseStallTimeout, responseReadTimeout = savedStall, savedRead })
	tests := []struct {
		name     string
		status   int
		trickle  bool
		stall    time.Duration
		timeout  time.Duration
		wantErr  string
		repeated bool
	}{
		{name: "silent body of 404 is not read", status: http.StatusNotFound,
			stall: 200 * time.Millisecond, wantErr: "vault secret secret/foo not found"},
		{name: "silent body of 403 is not repeated", status: http.StatusForbidden,
			stall: 200 * time.Millisecond, wantErr: "read vault error: response stalled"},
		{name: "silent body of 500 is repeated", status: http.StatusInternalServerError,
			stall: 200 * time.Millisecond, wantErr: "read vault error: response stalled",
			repeated: true},
		// The silence watchdog stays far above the 50ms writes of a busy runner.
		{name: "attempt timeout covers a slow body", status: http.StatusOK, trickle: true,
			stall: time.Second, timeout: 300 * time.Millisecond, wantErr: "Client.Timeout",
			repeated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responseStallTimeout = tt.stall
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				r *http.Request) {
				requests.Add(1)
				w.WriteHeader(tt.status)
				w.(http.Flusher).Flush()
				for tt.trickle {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(50 * time.Millisecond):
					}
					_, _ = w.Write([]byte(" "))
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer srv.Close()
			c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: "tok",
				HTTPTimeout: tt.timeout, BackoffOptions: oneRetry(), Stderr: io.Discard})
			if err != nil {
				t.Fatalf("NewVaultClient() error = %v", err)
			}
			_, err = c.ReadVaultKVv2(context.Background(), vaultFooRef)
			// Only the slow 200 hides its cause inside the error of net/http.
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) ||
				(tt.status != http.StatusOK && !strings.HasPrefix(err.Error(), tt.wantErr)) {
				t.Errorf("VaultClient.ReadVaultKVv2() error = %v, want %q", err, tt.wantErr)
			}
			if n := requests.Load(); (n > 1) != tt.repeated {
				t.Errorf("sent %d requests, repeated %v", n, tt.repeated)
			}
		})
	}
}

func TestVaultClient_ReadVaultKVv2RedirectDropsToken(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		for _, name := range []string{"Authorization", "X-Vault-Token"} {
			if got := r.Header.Get(name); got != "" {
				t.Errorf("%s reached another origin: %q", name, got)
			}
		}
		_, _ = w.Write([]byte(vaultSecretJSON))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, err := NewVaultClient(VaultOptions{Address: srv.URL, Token: "s.token"})
	if err != nil {
		t.Fatalf("NewVaultClient() error = %v", err)
	}
	got, err := c.ReadVaultKVv2(context.Background(), vaultFooRef)
	if err != nil || got != "hunter2" {
		t.Errorf("VaultClient.ReadVaultKVv2() = %q, %v, want hunter2", got, err)
	}
}
