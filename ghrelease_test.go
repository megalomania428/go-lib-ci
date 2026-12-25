// Package ci is documented in doc.go.
package ci

// cspell:ignore commitish apihttp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type apiStep struct {
	method, path, body, link string
	status                   int
}

func githubSequence(t *testing.T, steps []apiStep) *GitHubClient {
	t.Helper()
	index := 0
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer token" ||
				r.Header.Get("Accept") != githubAcceptV3 ||
				r.Header.Get("X-GitHub-Api-Version") != githubAPIVersion {
				t.Error("missing API headers")
			}
			if index >= len(steps) {
				t.Errorf("unexpected %s %s", r.Method, r.URL)
				w.WriteHeader(500)
				return
			}
			s := steps[index]
			index++
			if r.Method != s.method || r.URL.RequestURI() != s.path {
				t.Errorf(
					"step %d: got %s %s want %s %s",
					index,
					r.Method,
					r.URL.RequestURI(),
					s.method,
					s.path,
				)
			}
			if s.link != "" {
				w.Header().Set("Link", s.link)
			}
			if s.status == 0 {
				s.status = 200
			}
			w.WriteHeader(s.status)
			_, _ = io.WriteString(w, s.body)
		}),
	)
	t.Cleanup(func() {
		server.Close()
		if index != len(steps) {
			t.Errorf("called %d of %d steps", index, len(steps))
		}
	})
	c, err := NewGitHubClient(
		WithGitHubRepo("owner/repo"),
		WithGitHubToken("token"),
		WithGitHubAPIBaseURL(
			server.URL,
		),
		WithGitHubUploadBaseURL(server.URL),
		WithGitHubHTTPClient(server.Client()),
		WithGitHubBackoff(
			BackoffOptions{MaxRetriesTime: -1},
		),
		WithGitHubNoProgressBar(true),
		WithGitHubStderr(io.Discard),
	)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const releasePath = "/repos/owner/repo/releases"

func TestNewGitHubClient(t *testing.T) {
	t.Run("strict repository", func(t *testing.T) {
		for _, repo := range []string{"./r", "o/..", "o/.", "../r", "o/a b", "a?/b",
			"o/r#", "o/%2F", "o/é", "o/\x00", "o/r\n"} {
			_, err := NewGitHubClient(WithGitHubRepo(repo), WithGitHubAnonymous(true))
			if err == nil || !strings.Contains(err.Error(), "owner/name") {
				t.Errorf("repo %q: %v", repo, err)
			}
		}
	})
	t.Run("endpoint validation", func(t *testing.T) {
		u := httptest.NewRequest("GET", "https://example.test", nil).URL
		u.Host = "[not-ip]"
		if validGitHubURL(u) {
			t.Error("accepted a malformed IP literal")
		}
		for _, raw := range []string{"", "ftp://h", "https:/api", "https:///api",
			"ht!tp://invalid-url-with-spaces and stuff",
			"https://[", "https://:443", "https://host:65536", "https://[not-ip]",
			"https://user@host", "https://user:private@host", "https://@host",
			"https://h?", "https://h#", "https://h/p?q=1", "https://h/p#part",
			"https://\t/api", "https://h/\nx", "https://h/\rx", "https://h/a b",
			`https://h/a\b`, "https://h/\u00a0x"} {
			for _, opt := range []GitHubOption{WithGitHubAPIBaseURL(raw),
				WithGitHubUploadBaseURL(raw)} {
				_, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"), opt)
				if err == nil || strings.Contains(err.Error(), "private") {
					t.Errorf("base %q: %v", raw, err)
				}
			}
		}
		c, err := NewGitHubClient(WithGitHubRepo("a.B_1-x/.hidden"),
			WithGitHubAnonymous(true), WithGitHubAPIBaseURL(""),
			WithGitHubAPIBaseURL("HTTPS://h/api%2Fv3///"),
			WithGitHubUploadBaseURL("https://[::1]:8443/up/"))
		if err != nil || c.api != "HTTPS://h/api%2Fv3" || c.upload != "https://[::1]:8443/up" {
			t.Fatalf("valid prefixes: %+v, %v", c, err)
		}
	})
	t.Run("validation order", func(t *testing.T) {
		for _, tt := range []struct{ repo, api, upload, want string }{
			{"bad", "", "", "owner/name"},
			{"o/r", "", "", "API base URL"},
			{"o/r", "https://example.test", "", "upload base URL"},
		} {
			for _, token := range []string{"", "bad\ntoken"} {
				_, err := NewGitHubClient(WithGitHubToken(token),
					WithGitHubUploadBaseURL(tt.upload), WithGitHubAPIBaseURL(tt.api),
					WithGitHubRepo(tt.repo))
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("got %v, want error about %s", err, tt.want)
				}
			}
		}
	})
	t.Run("invalid token", func(t *testing.T) {
		for _, token := range []string{"private\nx", "a\x7f" + "private", "private\x00x"} {
			_, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubAnonymous(true),
				WithGitHubToken(token))
			if err == nil || strings.Contains(err.Error(), "private") {
				t.Errorf("invalid token: %v", err)
			}
		}
		_, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken(" \t\r\n"))
		if !errors.Is(err, ErrMissingOption) {
			t.Fatalf("missing token: %v", err)
		}
	})
	for _, opts := range [][]GitHubOption{nil, {WithGitHubRepo("owner/repo")},
		{WithGitHubRepo("owner/repo"), WithGitHubAnonymous(false)}} {
		if _, err := NewGitHubClient(opts...); !errors.Is(err, ErrMissingOption) {
			t.Fatal(err)
		}
	}
	for _, repo := range []string{"owner", "o/r/x", "/r", "o/"} {
		if _, err := NewGitHubClient(WithGitHubRepo(repo), WithGitHubToken("t")); err == nil {
			t.Fatal(repo)
		}
	}
	c, err := NewGitHubClient(
		WithGitHubRepo("o/r"),
		WithGitHubToken("t"),
		WithGitHubHTTPClient(nil),
		WithGitHubStderr(nil),
	)
	if err != nil || c.api != defaultAPIBaseURL ||
		c.upload != "https://uploads.github.com" ||
		c.http == nil ||
		c.stderr == nil {
		t.Fatalf("%+v %v", c, err)
	}
	if tr, ok := c.http.Transport.(*http.Transport); !ok ||
		tr.ResponseHeaderTimeout != defaultConnectTimeout {
		t.Fatalf("default HTTP client has no timeout: %+v", c.http.Transport)
	}
	if got := (&GitHubAPIError{400, "bad"}).Error(); got != "GitHub API 400: bad" {
		t.Fatal(got)
	}
}

func TestNewGitHubClient_Anonymous(t *testing.T) {
	for _, tt := range []struct{ name, token, want string }{
		{"empty token", "", ""},
		{"token", "secret", "Bearer secret"},
		{"blank token", " \t ", ""},
		{"trimmed token", "  secret  ", "Bearer secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					values := r.Header.Values("Authorization")
					if len(values) > 1 || (len(values) == 0) != (tt.want == "") {
						t.Errorf("unexpected Authorization header: %q", values)
					}
					got = append(got, r.Header.Get("Authorization"))
					_, _ = io.WriteString(w, `{}`)
				}),
			)
			t.Cleanup(server.Close)
			c, err := NewGitHubClient(
				WithGitHubRepo("owner/repo"),
				WithGitHubToken(tt.token),
				WithGitHubAnonymous(true),
				WithGitHubAPIBaseURL(server.URL),
				WithGitHubHTTPClient(server.Client()),
				WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}),
				WithGitHubStderr(io.Discard),
			)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.CheckRepository(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := c.FindRelease(context.Background(),
				WithReleaseTag("app-v1")); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, []string{tt.want, tt.want}) {
				t.Errorf("Authorization headers = %q, want %q twice", got, tt.want)
			}
		})
	}
}
func TestGitHubClient_FindRelease(t *testing.T) {
	ctx := context.Background()
	t.Run("reject tag before lookup", func(t *testing.T) {
		c := githubSequence(t, nil)
		for _, tag := range []string{".", "..", "a/.", "a/../b", "x//y", "/v", "v/",
			"a\tb", "x\r", "v\n", "\u0081", "\xff"} {
			for _, draft := range []bool{false, true} {
				opts := []ReleaseOption{WithReleaseTag(tag), WithReleaseDraft(draft)}
				for _, lookup := range []func(context.Context, ...ReleaseOption) (*Release, error){
					c.FindRelease, c.EnsureRelease,
				} {
					_, err := lookup(ctx, opts...)
					if err == nil || !strings.Contains(err.Error(), "tag") {
						t.Errorf("tag %q, draft %t: %v", tag, draft, err)
					}
				}
			}
		}
	})
	t.Run("whole tag escaped once", func(t *testing.T) {
		c := githubSequence(t, []apiStep{{method: "GET", body: `{"id":1}`,
			path: releasePath + "/tags/v1%2Fx%20%23%3F%25"}})
		if _, err := c.FindRelease(ctx, WithReleaseTag("v1/x #?%")); err != nil {
			t.Fatal(err)
		}
	})
	c := githubSequence(t, []apiStep{
		{
			method: "GET",
			path:   releasePath + "/tags/app-v1",
			body: `{"id":5,"tag_name":"app-v1","prerelease":true,"assets":[` +
				`{"id":1,"name":"a.tgz","digest":"sha256:abc"},{"id":2,"name":"b.tgz"}]}`,
		},
		{
			method: "GET",
			path:   releasePath + "/tags/app-v2",
			body:   `{"id":6,"tag_name":"app-v2"}`,
		},
		{
			method: "GET",
			path:   releasePath + "/5/assets?per_page=100",
			body:   `[{"id":1,"name":"a.tgz","digest":"sha256:abc"},{"id":2,"name":"b.tgz"}]`,
		},
		{method: "GET", path: releasePath + "/tags/missing", body: `{}`, status: 404},
		{
			method: "GET",
			path:   releasePath + "?per_page=100",
			body: `[{"id":9,"draft":true,"tag_name":"v999"},{"id"` +
				`:1,"draft":false,"tag_name":"v999"}]`,
			link: `<` + releasePath + `?page=2>; rel="next", <other>; rel="last"`,
		},
		{
			method: "GET",
			path:   releasePath + "?page=2",
			body: `[{"id":2,"draft":true,"tag_name":"other"},{"id` +
				`":3,"draft":true,"tag_name":"v999"},{"id":7,"d` +
				`raft":true,"tag_name":"v999"}]`,
		},
		{method: "GET", path: releasePath + "?per_page=100", body: `[]`},
	})
	if _, err := c.FindRelease(ctx); !errors.Is(err, ErrMissingOption) {
		t.Fatal(err)
	}
	r, err := c.FindRelease(ctx, WithReleaseTag("app-v1"))
	if err != nil || r.ID != 5 || !r.Prerelease || len(r.Assets) != 2 ||
		r.Assets[0].Digest != "sha256:abc" || r.Assets[1].Digest != "" {
		t.Fatalf("%v %v", r, err)
	}
	r, err = c.FindRelease(ctx, WithReleaseTag("app-v2"))
	if err != nil || r.ID != 6 || r.Prerelease || r.Assets != nil {
		t.Fatalf("%v %v", r, err)
	}
	assets, err := c.ListAssets(ctx, WithAssetRelease(5))
	if err != nil || len(assets) != 2 || assets[0].Digest != "sha256:abc" ||
		assets[1].Digest != "" {
		t.Fatalf("%v %v", assets, err)
	}
	r, err = c.FindRelease(ctx, WithReleaseTag("missing"))
	if err != nil || r != nil {
		t.Fatalf("%v %v", r, err)
	}
	r, err = c.FindRelease(ctx, WithReleaseTag("v999"), WithReleaseDraft(true))
	if err != nil || r.ID != 3 {
		t.Fatalf("%v %v", r, err)
	}
	r, err = c.FindRelease(ctx, WithReleaseTag("none"), WithReleaseDraft(true))
	if err != nil || r != nil {
		t.Fatalf("%v %v", r, err)
	}
	for _, draft := range []bool{false, true} {
		t.Run(fmt.Sprint(draft), func(t *testing.T) {
			path := releasePath + "/tags/x"
			if draft {
				path = releasePath + "?per_page=100"
			}
			c := githubSequence(t, []apiStep{{method: "GET", path: path, body: "broken"}})
			if _, err := c.FindRelease(
				ctx,
				WithReleaseTag("x"),
				WithReleaseDraft(draft),
			); err == nil {
				t.Fatal("decode error")
			}
		})
	}
}
func TestGitHubClient_EnsureRelease(t *testing.T) {
	ctx := context.Background()
	get := func(body string, code int) apiStep {
		return apiStep{method: "GET", path: releasePath + "/tags/x", body: body, status: code}
	}
	post := func(body string, code int) apiStep {
		return apiStep{method: "POST", path: releasePath, body: body, status: code}
	}
	patch := func(code int) apiStep {
		return apiStep{
			method: "PATCH",
			path:   releasePath + "/4",
			body:   `{"id":4,"name":"new","body":"notes"}`,
			status: code,
		}
	}
	for _, tt := range []struct {
		name  string
		steps []apiStep
		fail  bool
	}{
		{"unchanged", []apiStep{get(`{"id":4,"name":"new","body":"notes"}`, 200)}, false},
		{"update", []apiStep{get(`{"id":4}`, 200), patch(200)}, false},
		{"update failure", []apiStep{get(`{"id":4}`, 200), patch(400)}, true},
		{"find failure", []apiStep{get(`{}`, 400)}, true},
		{"create", []apiStep{get(`{}`, 404), post(`{"id":4,"tag_name":"x"}`, 201)}, false},
		{"create failure", []apiStep{get(`{}`, 404), post(`{}`, 400)}, true},
		{
			"create validation",
			[]apiStep{get(`{}`, 404), post(`{"message":"validation"}`, 422)},
			true,
		},
		{
			"race",
			[]apiStep{
				get(`{}`, 404),
				post(`{"errors":[{"code":"already_exists"}]}`, 422),
				get(`{"id":4}`, 200),
				patch(200),
			},
			false,
		},
		{
			"race missing",
			[]apiStep{get(`{}`, 404), post(`already_exists`, 422), get(`{}`, 404)},
			true,
		},
		{
			"race find failure",
			[]apiStep{get(`{}`, 404), post(`already_exists`, 422), get(`{}`, 400)},
			true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := githubSequence(t, tt.steps)
			r, err := c.EnsureRelease(
				ctx,
				WithReleaseTag("x"),
				WithReleaseName("new"),
				WithReleaseBody("notes"),
				WithReleaseTarget("master"),
			)
			if (err != nil) != tt.fail {
				t.Fatalf("%v %v", r, err)
			}
			if !tt.fail && (r == nil || r.ID != 4) {
				t.Fatal(r)
			}
		})
	}
}
func TestGitHubClient_updateRelease(t *testing.T) {
	tests := []struct {
		name               string
		opts               []ReleaseOption
		wantName, wantBody string
		payload            string
	}{
		{name: "omitted", wantName: "old", wantBody: "notes"},
		{name: "unchanged name", opts: []ReleaseOption{WithReleaseName("old")},
			wantName: "old", wantBody: "notes"},
		{name: "unchanged body", opts: []ReleaseOption{WithReleaseBody("notes")},
			wantName: "old", wantBody: "notes"},
		{name: "name only", opts: []ReleaseOption{WithReleaseName("new")},
			wantName: "new", wantBody: "notes", payload: `{"name":"new"}`},
		{name: "body only", opts: []ReleaseOption{WithReleaseBody("new notes")},
			wantName: "old", wantBody: "new notes", payload: `{"body":"new notes"}`},
		{name: "clear name", opts: []ReleaseOption{WithReleaseName("")},
			wantBody: "notes", payload: `{"name":""}`},
		{name: "clear body", opts: []ReleaseOption{WithReleaseBody("")},
			wantName: "old", payload: `{"body":""}`},
		{name: "clear both", opts: []ReleaseOption{WithReleaseName(""), WithReleaseBody("")},
			payload: `{"body":"","name":""}`},
		{name: "change both", opts: []ReleaseOption{
			WithReleaseName("new"), WithReleaseBody("new notes")},
			wantName: "new", wantBody: "new notes",
			payload: `{"body":"new notes","name":"new"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			want := Release{ID: 4, Name: tt.wantName, Body: tt.wantBody}
			c, err := NewGitHubClient(WithGitHubRepo("owner/repo"), WithGitHubToken("token"),
				WithGitHubHTTPClient(&http.Client{Transport: testRoundTrip(
					func(r *http.Request) (*http.Response, error) {
						calls++
						data, err := io.ReadAll(r.Body)
						if err != nil || string(data) != tt.payload ||
							r.Method != http.MethodPatch || r.URL.Path != releasePath+"/4" {
							t.Errorf("PATCH payload %q, method %s, path %s, error %v",
								data, r.Method, r.URL.Path, err)
						}
						body, err := json.Marshal(want)
						if err != nil {
							t.Fatal(err)
						}
						return &http.Response{StatusCode: 200, Header: http.Header{},
							Body: io.NopCloser(bytes.NewReader(body))}, nil
					})}), WithGitHubStderr(io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			original := &Release{ID: 4, Name: "old", Body: "notes"}
			got, err := c.updateRelease(context.Background(), original, releaseOptions(tt.opts))
			if err != nil || got == nil || got.ID != want.ID ||
				got.Name != want.Name || got.Body != want.Body {
				t.Fatalf("updateRelease() = %+v, error %v, want %+v", got, err, want)
			}
			wantCalls := 1
			if tt.payload == "" {
				wantCalls = 0
				if got != original {
					t.Error("unchanged release was not returned")
				}
			}
			if calls != wantCalls {
				t.Fatalf("PATCH calls = %d, want %d", calls, wantCalls)
			}
		})
	}
}
func TestGitHubClient_EnsureDraftRace(t *testing.T) {
	ctx := context.Background()
	list := func(body string, code int) apiStep {
		return apiStep{
			method: "GET",
			path:   releasePath + "?per_page=100",
			body:   body,
			status: code,
		}
	}
	post := apiStep{
		method: "POST",
		path:   releasePath,
		body:   `{"id":9,"tag_name":"v999","draft":true}`,
	}
	for _, tt := range []struct {
		name  string
		steps []apiStep
		id    int64
		fail  bool
	}{
		{"lowest existing", []apiStep{list(`[{"id":4,"tag_name":"v999","draft":true,"name"`+
			`:"old"}]`, 200)}, 4, false},
		{"converge", []apiStep{list(`[]`, 200), post, list(`[{"id":3,"tag_name":"v999","dr`+
			`aft":true},{"id":9,"tag_name":"v999","draft":t`+
			`rue}]`, 200), {
			method: "DELETE",
			path:   releasePath + "/9",
			status: 204,
		}}, 3, false},
		{"alone", []apiStep{list(`[]`, 200), post, list(`[{"id":9,"tag_name":"v999","draft`+
			`":true}]`, 200)}, 9, false},
		{"not yet visible", []apiStep{list(`[]`, 200), post, list(`[]`, 200)}, 9, false},
		{"post-list fails", []apiStep{list(`[]`, 200), post, list(`{}`, 400)}, 0, true},
		{"delete fails", []apiStep{list(`[]`, 200), post, list(`[{"id":3,"tag_name":"v999"`+
			`,"draft":true}]`, 200), {
			method: "DELETE",
			path:   releasePath + "/9",
			status: 400,
		}}, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := githubSequence(t, tt.steps)
			r, err := c.EnsureRelease(ctx, WithReleaseTag("v999"), WithReleaseDraft(true))
			if (err != nil) != tt.fail || (!tt.fail && r.ID != tt.id) {
				t.Fatalf("%v %v", r, err)
			}
		})
	}
}
func TestGitHubClient_UploadAsset(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := githubSequence(t, []apiStep{
		{
			method: "GET",
			path:   releasePath + "/5/assets?per_page=100",
			body:   `[{"id":1,"name":"asset.bin"},{"id":2,"name":"keep"}]`,
			link:   `<` + releasePath + `/5/assets?page=2>; rel="next"`,
		},
		{
			method: "GET",
			path:   releasePath + "/5/assets?page=2",
			body:   `[{"id":3,"name":"asset.bin"}]`,
		},
		{method: "DELETE", path: releasePath + "/assets/1", status: 204},
		{method: "DELETE", path: releasePath + "/assets/3", status: 404},
		{
			method: "POST",
			path:   releasePath + "/5/assets?name=asset.bin",
			body:   `{"id":7,"name":"asset.bin"}`,
		},
		{method: "POST", path: releasePath + "/5/assets?name=payload", body: `{"id":8}`},
	})
	asset, err := c.UploadAsset(
		ctx,
		WithAssetRelease(5),
		WithAssetPath(file),
		WithAssetName("asset.bin"),
		WithAssetReplace(true),
	)
	if err != nil || asset.ID != 7 {
		t.Fatalf("%v %v", asset, err)
	}
	if _, err := c.UploadAsset(ctx, WithAssetRelease(5), WithAssetPath(file)); err != nil {
		t.Fatal(err)
	}
	for _, opts := range [][]AssetOption{
		nil,
		{WithAssetRelease(1)},
		{WithAssetRelease(1), WithAssetPath("/missing/file")},
		{WithAssetRelease(1), WithAssetPath(t.TempDir())},
	} {
		if _, err := c.UploadAsset(ctx, opts...); err == nil {
			t.Fatal("validation failure")
		}
	}
	if _, err := c.ListAssets(ctx); !errors.Is(err, ErrMissingOption) {
		t.Fatal(err)
	}
	if err := c.DeleteAsset(ctx); !errors.Is(err, ErrMissingOption) {
		t.Fatal(err)
	}
	if err := c.DeleteRelease(ctx); !errors.Is(err, ErrMissingOption) {
		t.Fatal(err)
	}
}

const assetConflictResponse = `{"message":"Validation Failed","errors":[` +
	`{"resource":"ReleaseAsset","code":"already_exists","field":"name"}]}`

func TestGitHubClient_UploadAssetConflict(t *testing.T) {
	file := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	list := func(body string) apiStep {
		return apiStep{method: "GET", path: releasePath + "/1/assets?per_page=100",
			body: body}
	}
	post := func(body string, status int) apiStep {
		return apiStep{method: "POST", path: releasePath + "/1/assets?name=asset.bin",
			body: body, status: status}
	}
	remove := func(status int) apiStep {
		return apiStep{method: "DELETE", path: releasePath + "/assets/2", status: status}
	}
	matching := `[{"id":2,"name":"asset.bin"},{"id":3,"name":"keep"}]`
	success := `{"id":7,"name":"asset.bin"}`
	last := strings.ReplaceAll(assetConflictResponse, "Validation Failed", "Last failure")
	for _, tt := range []struct {
		name    string
		replace bool
		steps   []apiStep
		status  int
		message string
	}{
		{
			name: "conflict resolved", replace: true,
			steps: []apiStep{list(`[]`), post(assetConflictResponse, 422),
				list(matching), remove(204), post(success, 201)},
		},
		{
			name: "concurrent deletion returns 404", replace: true,
			steps: []apiStep{list(`[]`), post(assetConflictResponse, 422),
				list(matching), remove(404), post(success, 201)},
		},
		{
			name: "conflict already disappeared", replace: true,
			steps: []apiStep{list(`[]`), post(assetConflictResponse, 422),
				list(`[{"id":3,"name":"keep"}]`), post(success, 201)},
		},
		{
			name: "third attempt succeeds", replace: true,
			steps: []apiStep{list(`[]`), post(assetConflictResponse, 422),
				list(matching), remove(204), post(assetConflictResponse, 422),
				list(matching), remove(204), post(success, 201)},
		},
		{
			name: "three conflicts return last error", replace: true,
			steps: []apiStep{list(`[]`), post(assetConflictResponse, 422),
				list(matching), remove(204), post(assetConflictResponse, 422),
				list(matching), remove(204), post(last, 422)},
			status: 422, message: last,
		},
		{
			name:   "replace disabled",
			steps:  []apiStep{post(assetConflictResponse, 422)},
			status: 422, message: assetConflictResponse,
		},
		{
			name: "other validation failure", replace: true,
			steps:  []apiStep{list(`[]`), post(`{"message":"Validation Failed"}`, 422)},
			status: 422, message: `{"message":"Validation Failed"}`,
		},
		{
			name: "other status with duplicate diagnostic", replace: true,
			steps:  []apiStep{list(`[]`), post(assetConflictResponse, 409)},
			status: 409, message: assetConflictResponse,
		},
		{
			name: "relist fails", replace: true,
			steps: []apiStep{list(`[]`), post(assetConflictResponse, 422),
				{method: "GET", path: releasePath + "/1/assets?per_page=100",
					body: "list failed", status: 400}},
			status: 400, message: "list failed",
		},
		{
			name: "replacement deletion fails", replace: true,
			steps: []apiStep{list(`[]`), post(assetConflictResponse, 422),
				list(matching), {method: "DELETE", path: releasePath + "/assets/2",
					body: "delete failed", status: 400}},
			status: 400, message: "delete failed",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := githubSequence(t, tt.steps)
			got, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
				WithAssetPath(file), WithAssetName("asset.bin"),
				WithAssetReplace(tt.replace))
			if tt.status == 0 {
				if err != nil || got == nil || got.ID != 7 || got.Name != "asset.bin" {
					t.Fatalf("UploadAsset() = %+v, error %v", got, err)
				}
				return
			}
			var api *GitHubAPIError
			if got != nil || !errors.As(err, &api) || api.StatusCode != tt.status ||
				api.Message != tt.message {
				t.Fatalf("UploadAsset() = %+v, error %v, want %d %q",
					got, err, tt.status, tt.message)
			}
		})
	}
}
func TestGitHubClient_UploadAssetReplaceRequestError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := githubSequence(t, []apiStep{{method: "GET",
		path: releasePath + "/1/assets?per_page=100", body: `[]`}})
	c.upload = "http://["
	got, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
		WithAssetPath(file), WithAssetReplace(true))
	var api *GitHubAPIError
	if got != nil || err == nil || errors.As(err, &api) ||
		!strings.Contains(err.Error(), "create GitHub request") {
		t.Fatalf("UploadAsset() = %+v, error %v", got, err)
	}
}
func TestGitHubClient_UploadAssetDisconnect(t *testing.T) {
	file := filepath.Join(t.TempDir(), "asset.bin")
	content := "complete payload"
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, replace := range []bool{false, true} {
		for _, truncated := range []bool{false, true} {
			t.Run(fmt.Sprintf("replace=%t/truncated=%t", replace, truncated),
				func(t *testing.T) {
					var lock sync.Mutex
					uploads := 0
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
						r *http.Request) {
						if r.Method == http.MethodGet {
							_, _ = io.WriteString(w, `[]`)
							return
						}
						lock.Lock()
						uploads++
						call := uploads
						lock.Unlock()
						if call > 1 {
							w.WriteHeader(422)
							_, _ = io.WriteString(w, assetConflictResponse)
							return
						}
						data, err := io.ReadAll(r.Body)
						if r.Method != http.MethodPost || string(data) != content || err != nil ||
							r.ContentLength != int64(len(content)) ||
							r.Header.Get("Content-Type") != "application/octet-stream" {
							t.Errorf("upload %q, method %s, length %d, error %v", data,
								r.Method, r.ContentLength, err)
						}
						if truncated {
							w.Header().Set("Content-Length", "100")
							_, _ = io.WriteString(w, `{"id":`)
							return
						}
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
					}))
					t.Cleanup(server.Close)
					c, err := NewGitHubClient(WithGitHubRepo("owner/repo"),
						WithGitHubToken("token"), WithGitHubAPIBaseURL(server.URL),
						WithGitHubUploadBaseURL(server.URL), WithGitHubHTTPClient(server.Client()),
						WithGitHubBackoff(fastBackoff()), WithGitHubNoProgressBar(true),
						WithGitHubStderr(io.Discard))
					if err != nil {
						t.Fatal(err)
					}
					got, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
						WithAssetPath(file), WithAssetReplace(replace))
					lock.Lock()
					calls := uploads
					lock.Unlock()
					if err == nil || got != nil || calls != 1 {
						t.Fatalf("UploadAsset() = %+v, error %v, uploads %d, want one",
							got, err, calls)
					}
					var api *GitHubAPIError
					if errors.As(err, &api) {
						t.Fatalf("ambiguous upload was retried: %v", err)
					}
				})
		}
	}
}
func TestGitHubClient_AssetFailures(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, steps := range [][]apiStep{
		{{method: "GET", path: releasePath + "/1/assets?per_page=100", body: "invalid"}},
		{
			{
				method: "GET",
				path:   releasePath + "/1/assets?per_page=100",
				body:   `[{"id":2,"name":"file"}]`,
			},
			{method: "DELETE", path: releasePath + "/assets/2", status: 400},
		},
		{
			{method: "GET", path: releasePath + "/1/assets?per_page=100", body: `[]`},
			{method: "POST", path: releasePath + "/1/assets?name=file", status: 400},
		},
	} {
		c := githubSequence(t, steps)
		if _, err := c.UploadAsset(
			ctx,
			WithAssetRelease(1),
			WithAssetPath(file),
			WithAssetReplace(true),
		); err == nil {
			t.Fatal("expected failure")
		}
	}
	c := githubSequence(
		t,
		[]apiStep{
			{method: "DELETE", path: releasePath + "/1", status: 404},
			{method: "DELETE", path: releasePath + "/2", status: 204},
			{method: "DELETE", path: releasePath + "/3", status: 400},
		},
	)
	if err := c.DeleteRelease(ctx, WithReleaseID(1)); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteRelease(ctx, WithReleaseID(2)); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteRelease(ctx, WithReleaseID(3)); err == nil {
		t.Fatal("delete error")
	}
}
func fastBackoff() BackoffOptions {
	return BackoffOptions{
		MaxRetriesTime: 10 * time.Millisecond,
		BackoffInitial: time.Millisecond,
		BackoffStep:    time.Millisecond,
		BackoffCap:     time.Millisecond,
	}
}

type testRoundTrip func(*http.Request) (*http.Response, error)

func (f testRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestGitHubClient_request(t *testing.T) {
	ctx := context.Background()
	t.Run("payload headers and read-only links", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "empty")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct{ method, json, file, want string }{
			{"GET", "", "", ""}, {"DELETE", "", "", ""}, {"POST", "", "", ""},
			{"PATCH", "{}", "", "application/json"}, {"POST", "{}", "", "application/json"},
			{"POST", "", file, "application/octet-stream"},
		} {
			calls := 0
			rt := testRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if got := r.Header.Values("Content-Type"); len(got) > 1 ||
					(len(got) == 0) != (tt.want == "") || r.Header.Get("Content-Type") != tt.want {
					t.Errorf("%s Content-Type %q, want %q", tt.method, got, tt.want)
				}
				return &http.Response{StatusCode: 200, Body: http.NoBody,
					Header: http.Header{"Link": {`<https://[>; rel="next"`}}}, nil
			})
			c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"),
				WithGitHubHTTPClient(&http.Client{Transport: rt}), WithGitHubNoProgressBar(true),
				WithGitHubBackoff(fastBackoff()), WithGitHubStderr(io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.request(ctx, tt.method, c.api, []byte(tt.json), nil, tt.file, 0)
			if (err != nil) != (tt.method == "GET") || calls != 1 {
				t.Errorf("%s: %v, calls %d", tt.method, err, calls)
			}
		}
	})
	var pauses []time.Duration
	var pauseErr error
	original := retryWait
	retryWait = func(_ context.Context, delay time.Duration) error {
		pauses = append(pauses, delay)
		return pauseErr
	}
	t.Cleanup(func() { retryWait = original })
	for _, tt := range []struct {
		code  int
		rate  bool
		calls int
	}{{
		500,
		false,
		2,
	}, {
		429,
		false,
		2,
	}, {
		408,
		false,
		2,
	}, {
		403,
		true,
		2,
	}, {
		403,
		false,
		1,
	}, {
		400,
		false,
		1,
	}} {
		t.Run(fmt.Sprintf("%d-%t", tt.code, tt.rate), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls++
					if calls == 1 {
						if tt.rate {
							w.Header().Set("X-RateLimit-Remaining", "0")
						}
						w.WriteHeader(tt.code)
						_, _ = io.WriteString(w, `{"message":"failure"}`)
						return
					}
					_, _ = io.WriteString(w, `{"id":1}`)
				}),
			)
			defer server.Close()
			c, _ := NewGitHubClient(
				WithGitHubRepo("o/r"),
				WithGitHubToken("t"),
				WithGitHubAPIBaseURL(server.URL),
				WithGitHubBackoff(fastBackoff()),
				WithGitHubStderr(io.Discard),
			)
			_, err := c.FindRelease(ctx, WithReleaseTag("x"))
			if calls != tt.calls || (err != nil) != (tt.calls == 1) {
				t.Fatalf("calls %d err %v", calls, err)
			}
		})
	}
	c, _ := NewGitHubClient(
		WithGitHubRepo("o/r"),
		WithGitHubToken("t"),
		WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}),
		WithGitHubStderr(io.Discard),
	)
	for _, tt := range []struct {
		name      string
		transport testRoundTrip
	}{
		{
			"network",
			func(*http.Request) (*http.Response, error) {
				return nil, errors.New(
					"connection reset",
				)
			},
		},
		{"error body", func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 500,
				Header:     http.Header{},
				Body:       io.NopCloser(errorReader{}),
			}, nil
		}},
		{"success body", func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{},
				Body:       io.NopCloser(errorReader{}),
			}, nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c.http = &http.Client{Transport: tt.transport}
			if _, err := c.FindRelease(ctx, WithReleaseTag("x")); err == nil {
				t.Fatal("failure")
			}
		})
	}
	if _, err := c.request(ctx, "GET", "http://[", nil, nil, "", 0); err == nil {
		t.Fatal("bad URL")
	}
	t.Run("stalled body", func(t *testing.T) {
		original := responseStallTimeout
		responseStallTimeout = 50 * time.Millisecond
		t.Cleanup(func() { responseStallTimeout = original })
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
			r *http.Request) {
			calls++
			if calls > 1 {
				_, _ = io.WriteString(w, `{"id":1}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":`)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer server.Close()
		var diagnostic bytes.Buffer
		c, _ := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"),
			WithGitHubAPIBaseURL(server.URL), WithGitHubBackoff(fastBackoff()),
			WithGitHubStderr(&diagnostic))
		rel, err := c.FindRelease(ctx, WithReleaseTag("x"))
		if err != nil || rel == nil || rel.ID != 1 || calls != 2 ||
			!strings.Contains(diagnostic.String(), "response stalled for 50ms") {
			t.Fatalf("release %+v, calls %d, err %v, diagnostic %s", rel, calls, err,
				&diagnostic)
		}
	})
	t.Run("slow body", func(t *testing.T) {
		original := responseReadTimeout
		responseReadTimeout = 100 * time.Millisecond
		t.Cleanup(func() { responseReadTimeout = original })
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
			r *http.Request) {
			calls++
			if calls > 1 {
				_, _ = io.WriteString(w, `{"id":1}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":`)
			for {
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(10 * time.Millisecond):
					_, _ = io.WriteString(w, " ")
				}
			}
		}))
		defer server.Close()
		var diagnostic bytes.Buffer
		c, _ := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"),
			WithGitHubAPIBaseURL(server.URL), WithGitHubBackoff(fastBackoff()),
			WithGitHubStderr(&diagnostic))
		rel, err := c.FindRelease(ctx, WithReleaseTag("x"))
		if err != nil || rel == nil || rel.ID != 1 || calls != 2 ||
			!strings.Contains(diagnostic.String(), "response read exceeded 100ms") {
			t.Fatalf("release %+v, calls %d, err %v, diagnostic %s", rel, calls, err,
				&diagnostic)
		}
	})
	response := func(code int, body io.Reader) testRoundTrip {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{},
				Body: io.NopCloser(body)}, nil
		}
	}
	for _, tt := range []struct {
		name  string
		first testRoundTrip
		posts int
	}{
		{"server error", response(500, strings.NewReader("failure")), 1},
		{"timeout", response(408, strings.NewReader("failure")), 1},
		{"rate limited", response(429, strings.NewReader("failure")), 2},
		{"unreadable error", response(500, errorReader{}), 1},
		{"unreadable success", response(200, errorReader{}), 1},
		{"reset", func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("reset")}
		}, 1},
		{"dial", func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")}
		}, 2},
	} {
		t.Run("create "+tt.name, func(t *testing.T) {
			posts := 0
			c, _ := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"),
				WithGitHubBackoff(fastBackoff()), WithGitHubStderr(io.Discard),
				WithGitHubHTTPClient(&http.Client{Transport: testRoundTrip(
					func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet {
							return response(200, strings.NewReader("[]"))(r)
						}
						posts++
						if posts == 1 {
							return tt.first(r)
						}
						return response(201, strings.NewReader(`{"id":1}`))(r)
					})}))
			rel, err := c.EnsureRelease(ctx, WithReleaseTag("x"), WithReleaseDraft(true))
			if posts != tt.posts || (err != nil) != (tt.posts == 1) ||
				(err == nil && rel.ID != 1) {
				t.Fatalf("posts %d release %+v err %v", posts, rel, err)
			}
		})
	}
	if _, err := c.request(
		ctx,
		"POST",
		"http://example.test",
		nil,
		nil,
		"/missing/file",
		0,
	); err == nil {
		t.Fatal("open failure")
	}
	t.Run("link grammar", func(t *testing.T) {
		const host = "https://example.test"
		base := httptest.NewRequest("GET", host+"/a", nil).URL
		for _, tt := range []struct{ link, want string }{
			{"nonsense", ""}, {`<x>; rel="prev"`, ""}, {`<x> rel=next`, ""},
			{`<next>; type="json"; rel="next"`, host + "/next"},
			{`<x>; rel=next; flag;`, host + "/x"}, {`<x>; title=; rel=next`, host + "/x"},
			{`<x>; rel=next; title=old page`, ""}, {`<x>; rel=next; a=b=c`, ""},
			{`<x>; rel="next"x`, ""}, {`<x>; rel="next\`, ""},
			{`<x>; rel=next; title=a/b`, ""}, {`<x; rel=next`, ""},
			{`</a,b;c?q=x,y>; REL = "last NEXT"`, host + "/a,b;c?q=x,y"},
			{`<?q=%ZZ>; rel=prev, <?q=%2f+%25;x=1>; rel=next`, host + "/a?q=%2f+%25;x=1"},
			{`</n>; title="a\"b, c\\"; rel="ne\xt"`, host + "/n"},
			{`</p>; title=a<b, </n>; rel=next`, host + "/n"},
			{`</p>; title=a"b, </n>; rel="next"`, host + "/n"},
			{`</p>; title=a="b, </n>; rel="next"`, host + "/n"},
			{`</p>; x="a"="b, </n>; rel=next`, host + "/n"},
			{`</p>; ="x, </n>; rel=next`, host + "/n"},
			{`</p>; =bad; rel=next, </n>; rel=next`, host + "/n"},
			{`</p>; bad/name=x; rel=next, </n>; rel=next`, host + "/n"},
			{`</p>; rel=next; bad/name, </n>; rel=next`, host + "/n"},
			{`</p>; bad name="x, </n>; rel="next"`, host + "/n"},
			{`</p>; a="x, </q>; b="y, </n>; rel=next`, host + "/n"},
			{`</a, </b>; x="c, </n>; rel=next`, host + "/n"},
			{`</p>; x="a\, </n>; rel=next`, host + "/n"},
			{"</\xff>; rel=next, </n>; rel=next", host + "/n"},
			{"</p>; \xff=bad; rel=next, </n>; rel=next", host + "/n"},
			{`<https://EXAMPLE.test:0443/n>; rel=NEXT`, "https://EXAMPLE.test:0443/n"},
		} {
			got, err := nextPage([]string{tt.link}, base, base)
			if err != nil || got != tt.want {
				t.Errorf("%q: %q, %v; want %q", tt.link, got, err, tt.want)
			}
		}
		for _, target := range []string{"https://[", "//elsewhere.test/n", "%ZZ",
			"?cursor=%ZZ", "?q=%", "?q=%0", host + "/n?x=%20&y=%2G", host + "/n?%X0=2",
			"https://example.test:444/n", "http://example.test/n", // DevSkim: ignore DS137138
			"blob:https://example.test/id", "ftp://example.test/n", "//user@example.test/n"} {
			links := []string{"<" + target + ">; rel=next", "</later>; rel=next"}
			if got, err := nextPage(links, base, base); err == nil || got != "" {
				t.Errorf("accepted %q: %q, %v", target, got, err)
			}
		}
	})
	for _, tt := range []struct {
		name, after string
		code, calls int
		pauseErr    error
		overBudget  bool
	}{
		{name: "HTTP date over budget", after: "Wed, 01 Jan 2200 00:00:00 GMT",
			code: 429, calls: 1, overBudget: true},
		{name: "seconds overflow", after: "9223372037", code: 403, calls: 1,
			overBudget: true},
		{name: "secondary 403", after: "60", code: 403, calls: 2},
		{name: "secondary 429", after: "60", code: 429, calls: 2},
		{name: "pause canceled", after: "60", code: 403, calls: 1,
			pauseErr: context.Canceled},
		{name: "pause over budget", after: "3600", code: 403, calls: 1,
			overBudget: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pauses, pauseErr = nil, tt.pauseErr
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				_ *http.Request) {
				calls++
				if calls == 1 {
					w.Header().Set("Retry-After", tt.after)
					w.Header().Set("X-RateLimit-Remaining", "5")
					w.WriteHeader(tt.code)
					_, _ = io.WriteString(w, `{"message":"secondary rate limit"}`)
					return
				}
				_, _ = io.WriteString(w, `{"id":1}`)
			}))
			defer server.Close()
			backoff := fastBackoff()
			if !tt.overBudget {
				backoff.MaxRetriesTime = 2 * time.Minute
			}
			c, _ := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"),
				WithGitHubAPIBaseURL(server.URL), WithGitHubBackoff(backoff),
				WithGitHubStderr(io.Discard))
			_, err := c.FindRelease(ctx, WithReleaseTag("x"))
			if tt.overBudget {
				if !isGitHubStatus(err, tt.code) || calls != 1 || len(pauses) != 0 {
					t.Fatalf("calls %d err %v pauses %v", calls, err, pauses)
				}
				return
			}
			if calls != tt.calls || !errors.Is(err, tt.pauseErr) ||
				len(pauses) != 1 || pauses[0] != time.Minute+time.Millisecond {
				t.Fatalf("calls %d err %v pauses %v", calls, err, pauses)
			}
		})
	}
}

type releaseTestProgress struct{ err error }

func (p *releaseTestProgress) WrapReader(r io.Reader) io.ReadCloser {
	return io.NopCloser(r)
}
func (p *releaseTestProgress) WrapWriter(w io.Writer) io.WriteCloser {
	return nopWriteCloser{w}
}
func (p *releaseTestProgress) AddBytes(int64)   {}
func (p *releaseTestProgress) SetTotal(int64)   {}
func (p *releaseTestProgress) Finish(err error) { p.err = err }

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
func TestGitHubClientUploadProgressFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	bar := &releaseTestProgress{}
	original := releaseProgressBar
	releaseProgressBar = func(context.Context, ProgressOptions) ProgressBar { return bar }
	t.Cleanup(func() { releaseProgressBar = original })
	c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("token"),
		WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}),
		WithGitHubHTTPClient(&http.Client{Transport: testRoundTrip(
			func(*http.Request) (*http.Response, error) {
				return nil, errors.New("upload transport failed")
			})}), WithGitHubStderr(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.UploadAsset(context.Background(), WithAssetRelease(1), WithAssetPath(file))
	if err == nil || bar.err == nil || bar.err.Error() != err.Error() {
		t.Fatalf("progress reported success: returned %v, progress %v", err, bar.err)
	}
}
func TestGitHubClientEmptyAsset(t *testing.T) {
	file := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		if r.ContentLength != 0 {
			t.Errorf("empty asset length: %d", r.ContentLength)
		}
		_, _ = io.WriteString(w, `{"id":1}`)
	}))
	defer server.Close()
	c, _ := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("token"),
		WithGitHubUploadBaseURL(server.URL), WithGitHubNoProgressBar(true))
	if _, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
		WithAssetPath(file)); err != nil {
		t.Fatal(err)
	}
}
func TestGitHubClient_WritesNeedToken(t *testing.T) {
	file := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	var lock sync.Mutex
	var sent []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		lock.Lock()
		sent = append(sent, r.Method+" "+r.Header.Get("Authorization"))
		lock.Unlock()
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	client := func(token string) *GitHubClient {
		c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken(token),
			WithGitHubAnonymous(true), WithGitHubAPIBaseURL(server.URL),
			WithGitHubUploadBaseURL(server.URL), WithGitHubHTTPClient(server.Client()),
			WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}),
			WithGitHubNoProgressBar(true), WithGitHubStderr(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	ctx := context.Background()
	c := client("")
	for _, tt := range []struct {
		name  string
		write func() error
	}{
		{"EnsureRelease", func() error {
			_, err := c.EnsureRelease(ctx, WithReleaseTag("v1"))
			return err
		}},
		{"UploadAsset", func() error {
			_, err := c.UploadAsset(ctx, WithAssetRelease(1), WithAssetPath(file),
				WithAssetReplace(true))
			return err
		}},
		{"DeleteAsset", func() error { return c.DeleteAsset(ctx, WithAssetID(1)) }},
		{"DeleteRelease", func() error { return c.DeleteRelease(ctx, WithReleaseID(1)) }},
		{"EnsureRelease", func() error {
			_, err := c.EnsureRelease(ctx)
			return err
		}},
		{"UploadAsset", func() error {
			_, err := c.UploadAsset(ctx)
			return err
		}},
		{"DeleteAsset", func() error { return c.DeleteAsset(ctx) }},
		{"DeleteRelease", func() error { return c.DeleteRelease(ctx) }},
	} {
		if err := tt.write(); !errors.Is(err, ErrMissingOption) ||
			!strings.Contains(err.Error(), tt.name+": token") {
			t.Errorf("%s without a token: %v", tt.name, err)
		}
	}
	lock.Lock()
	written := len(sent)
	lock.Unlock()
	if written != 0 {
		t.Fatalf("writes without a token sent %d requests", written)
	}
	if _, err := c.FindRelease(ctx, WithReleaseTag("v1"),
		WithReleaseDraft(true)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListAssets(ctx, WithAssetRelease(1)); err != nil {
		t.Fatal(err)
	}
	if err := client("secret").DeleteAsset(ctx, WithAssetID(1)); err != nil {
		t.Fatal(err)
	}
	lock.Lock()
	defer lock.Unlock()
	want := []string{"GET ", "GET ", "DELETE Bearer secret"}
	if !reflect.DeepEqual(sent, want) {
		t.Fatalf("requests %q, want %q", sent, want)
	}
}
func TestGitHubClient_WritesCanceled(t *testing.T) {
	file := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := githubSequence(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, ensure := c.EnsureRelease(ctx, WithReleaseTag("v1"))
	_, upload := c.UploadAsset(ctx, WithAssetRelease(1), WithAssetPath(file),
		WithAssetReplace(true))
	for i, err := range []error{ensure, upload, c.DeleteAsset(ctx, WithAssetID(1)),
		c.DeleteRelease(ctx, WithReleaseID(1))} {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("write %d with a canceled context: %v", i, err)
		}
	}
}
func TestGitHubClient_UploadAssetName(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "payload")
	control := filepath.Join(dir, "bad\nname")
	for _, path := range []string{file, control} {
		if err := os.WriteFile(path, []byte("content"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := githubSequence(t, nil)
	for i, opts := range [][]AssetOption{
		{WithAssetPath(file), WithAssetName("")},
		{WithAssetPath(file), WithAssetName(".")},
		{WithAssetPath(file), WithAssetName("..")},
		{WithAssetPath(file), WithAssetName("dir/asset")},
		{WithAssetPath(file), WithAssetName("bad\x00name")},
		{WithAssetPath(file), WithAssetName("bad\xff")},
		{WithAssetPath(control)},
		{WithAssetPath(file + "/..")},
	} {
		opts = append(opts, WithAssetRelease(1), WithAssetReplace(true))
		if _, err := c.UploadAsset(context.Background(), opts...); err == nil ||
			!strings.Contains(err.Error(), "invalid asset name") {
			t.Errorf("case %d: %v", i, err)
		}
	}
}
func TestGitHubClient_UploadAssetFileChanges(t *testing.T) {
	const content = "content"
	replace := func(create func(string) error) func(string) error {
		return func(path string) error {
			if err := os.Remove(path); err != nil {
				return err
			}
			return create(path)
		}
	}
	fifo := func(path string) error { return unix.Mkfifo(path, 0o600) }
	directory := func(path string) error { return os.Mkdir(path, 0o755) }
	for _, tt := range []struct {
		name   string
		change func(string) error
		posts  int
		want   string
	}{
		{"fifo", replace(fifo), 0, "not a regular file"},
		{"directory", replace(directory), 0, "not a regular file"},
		{"shorter", func(path string) error { return os.Truncate(path, 3) }, 0,
			"shorter than 7 bytes"},
		{"longer", func(path string) error {
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return err
			}
			_, err = io.WriteString(f, " appended")
			return errors.Join(err, f.Close())
		}, 1, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "asset")
			if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			var lock sync.Mutex
			var retries strings.Builder
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				r *http.Request) {
				if r.Method == http.MethodGet {
					if err := tt.change(file); err != nil {
						t.Error(err)
					}
					_, _ = io.WriteString(w, `[]`)
					return
				}
				data, err := io.ReadAll(r.Body)
				lock.Lock()
				posts++
				lock.Unlock()
				if err != nil || string(data) != content ||
					r.ContentLength != int64(len(content)) {
					t.Errorf("upload %q, length %d, error %v", data, r.ContentLength, err)
				}
				_, _ = io.WriteString(w, `{"id":1}`)
			}))
			t.Cleanup(server.Close)
			c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("token"),
				WithGitHubAPIBaseURL(server.URL), WithGitHubUploadBaseURL(server.URL),
				WithGitHubHTTPClient(server.Client()), WithGitHubBackoff(fastBackoff()),
				WithGitHubNoProgressBar(true), WithGitHubStderr(&retries))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
					WithAssetPath(file), WithAssetReplace(true))
				done <- err
			}()
			select {
			case err = <-done:
			case <-time.After(lockPatience):
				t.Fatal("UploadAsset hung on the changed file")
			}
			lock.Lock()
			got := posts
			lock.Unlock()
			if got != tt.posts || (err == nil) != (tt.want == "") ||
				(err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("posts %d, error %v, want %d posts and %q",
					got, err, tt.posts, tt.want)
			}
			if strings.Contains(retries.String(), "failed:") {
				t.Fatalf("the changed file was retried:\n%s", retries.String())
			}
		})
	}
}
func TestGitHubClient_UploadAssetRedirect(t *testing.T) {
	file := filepath.Join(t.TempDir(), "asset")
	for _, tt := range []struct {
		name, content string
		cut           bool
		want          []string
		err           string
	}{
		{"resent", "content", false, []string{
			`/repos/o/r/releases/1/assets 7 [] "content"`, `/moved 7 [] "content"`}, ""},
		{"empty", "", false, []string{
			`/repos/o/r/releases/1/assets 0 [] ""`, `/moved 0 [] ""`}, ""},
		{"shortened", "content", true, []string{
			`/repos/o/r/releases/1/assets 7 [] "content"`}, "shorter than 7 bytes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.WriteFile(file, []byte(tt.content), 0o644); err != nil {
				t.Fatal(err)
			}
			var lock sync.Mutex
			var got []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				lock.Lock()
				got = append(got, fmt.Sprintf("%s %d %v %q", r.URL.Path, r.ContentLength,
					r.TransferEncoding, data))
				lock.Unlock()
				if r.URL.Path == "/moved" {
					_, _ = io.WriteString(w, `{"id":1}`)
					return
				}
				if tt.cut {
					if err := os.Truncate(file, 3); err != nil {
						t.Error(err)
					}
				}
				http.Redirect(w, r, "/moved", http.StatusTemporaryRedirect)
			}))
			t.Cleanup(server.Close)
			var retries strings.Builder
			c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("token"),
				WithGitHubAPIBaseURL(server.URL), WithGitHubUploadBaseURL(server.URL),
				WithGitHubHTTPClient(server.Client()), WithGitHubBackoff(fastBackoff()),
				WithGitHubNoProgressBar(true), WithGitHubStderr(&retries))
			if err != nil {
				t.Fatal(err)
			}
			asset, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
				WithAssetPath(file))
			lock.Lock()
			defer lock.Unlock()
			if !reflect.DeepEqual(got, tt.want) || (err == nil) != (tt.err == "") ||
				(err != nil && !strings.Contains(err.Error(), tt.err)) ||
				(err == nil && asset.ID != 1) || strings.Contains(retries.String(), "failed:") {
				t.Fatalf("asset %+v, error %v, requests %q, retries %q, want %q and %q",
					asset, err, got, retries.String(), tt.want, tt.err)
			}
		})
	}
}
func TestGitHubClient_UploadAssetVirtualFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/self/cmdline reports size 0 only on Linux")
	}
	c := githubSequence(t, nil)
	_, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
		WithAssetPath("/proc/self/cmdline"), WithAssetReplace(true))
	if err == nil || !strings.Contains(err.Error(), "data does not match the size 0") {
		t.Fatalf("UploadAsset(/proc/self/cmdline): %v", err)
	}
}

// truncatingProgress shortens the upload file when the request starts reading it.
type truncatingProgress struct {
	releaseTestProgress
	path      string
	truncated error
}

func (p *truncatingProgress) WrapReader(r io.Reader) io.ReadCloser {
	p.truncated = os.Truncate(p.path, 3)
	return io.NopCloser(r)
}
func TestGitHubClient_UploadAssetReadFailure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	bar := &truncatingProgress{path: file}
	original := releaseProgressBar
	releaseProgressBar = func(context.Context, ProgressOptions) ProgressBar { return bar }
	t.Cleanup(func() { releaseProgressBar = original })
	calls := 0
	c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("token"),
		WithGitHubBackoff(fastBackoff()), WithGitHubStderr(io.Discard),
		WithGitHubHTTPClient(&http.Client{Transport: testRoundTrip(
			func(r *http.Request) (*http.Response, error) {
				calls++
				if _, err := io.ReadAll(r.Body); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: 201, Header: http.Header{},
					Body: io.NopCloser(strings.NewReader(`{"id":1}`))}, nil
			})}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.UploadAsset(context.Background(), WithAssetRelease(1), WithAssetPath(file))
	if bar.truncated != nil || calls != 1 || !errors.Is(err, io.ErrUnexpectedEOF) ||
		!strings.Contains(err.Error(), file) || bar.err == nil {
		t.Fatalf("UploadAsset() error %v, calls %d, progress %v, truncate %v",
			err, calls, bar.err, bar.truncated)
	}
}
func TestGitHubClient_UploadAssetBases(t *testing.T) {
	file := filepath.Join(t.TempDir(), "asset.bin")
	if err := os.WriteFile(file, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	var lock sync.Mutex
	var api, upload []string
	record := func(calls *[]string, r *http.Request) {
		lock.Lock()
		defer lock.Unlock()
		*calls = append(*calls, r.Method+" "+r.URL.RequestURI())
	}
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		record(&api, r)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[{"id":4,"name":"asset.bin"}]`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(apiServer.Close)
	uploadServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		record(&upload, r)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"id":5}`)
	}))
	t.Cleanup(uploadServer.Close)
	c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("token"),
		WithGitHubAPIBaseURL(apiServer.URL), WithGitHubUploadBaseURL(uploadServer.URL),
		WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}),
		WithGitHubNoProgressBar(true), WithGitHubStderr(io.Discard))
	if err != nil {
		t.Fatal(err)
	}
	asset, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
		WithAssetPath(file), WithAssetReplace(true))
	lock.Lock()
	defer lock.Unlock()
	wantAPI := []string{"GET /repos/o/r/releases/1/assets?per_page=100",
		"DELETE /repos/o/r/releases/assets/4"}
	wantUpload := []string{"POST /repos/o/r/releases/1/assets?name=asset.bin"}
	if err != nil || asset.ID != 5 || !reflect.DeepEqual(api, wantAPI) ||
		!reflect.DeepEqual(upload, wantUpload) {
		t.Fatalf("asset %+v, error %v, API %q, upload %q", asset, err, api, upload)
	}
}
func TestGitHubClientDisconnect(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		_ *http.Request) {
		calls++
		if calls == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		_, _ = io.WriteString(w, `{"id":1}`)
	}))
	defer server.Close()
	c, _ := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("token"),
		WithGitHubAPIBaseURL(server.URL), WithGitHubBackoff(fastBackoff()),
		WithGitHubStderr(io.Discard))
	if _, err := c.FindRelease(context.Background(), WithReleaseTag("x")); err != nil ||
		calls != 2 {
		t.Fatalf("calls %d: %v", calls, err)
	}
}
func TestGitHubClientConcurrentDraft(t *testing.T) {
	var lock sync.Mutex
	var created sync.WaitGroup
	created.Add(2)
	var releases []Release
	var deleted []int64
	initialLists := 0
	initialReady := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
		r *http.Request) {
		switch r.Method {
		case "GET":
			lock.Lock()
			if initialLists < 2 {
				initialLists++
				if initialLists == 2 {
					close(initialReady)
				}
				lock.Unlock()
				<-initialReady
				_, _ = io.WriteString(w, `[]`)
				return
			}
			page := append([]Release(nil), releases...)
			lock.Unlock()
			_ = json.NewEncoder(w).Encode(page)
		case "POST":
			var payload struct {
				Tag   string `json:"tag_name"`
				Draft bool   `json:"draft"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			if payload.Tag != "v999" || !payload.Draft {
				t.Error("draft payload")
			}
			lock.Lock()
			rel := Release{ID: int64(len(releases) + 1), TagName: "v999", Draft: true}
			releases = append(releases, rel)
			lock.Unlock()
			created.Done()
			created.Wait()
			_ = json.NewEncoder(w).Encode(rel)
		case "DELETE":
			lock.Lock()
			deleted = append(deleted, 2)
			lock.Unlock()
			w.WriteHeader(204)
		default:
			t.Error("unexpected method")
		}
	}))
	defer server.Close()
	c, _ := NewGitHubClient(
		WithGitHubRepo("o/r"),
		WithGitHubToken("token"),
		WithGitHubAPIBaseURL(
			server.URL,
		),
		WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var callers sync.WaitGroup
	callers.Add(2)
	for range 2 {
		go func() {
			defer callers.Done()
			rel, err := c.EnsureRelease(ctx, WithReleaseTag("v999"), WithReleaseDraft(true))
			if err != nil || rel.ID != 1 {
				t.Errorf("draft convergence: %+v %v", rel, err)
			}
		}()
	}
	callers.Wait()
	if len(deleted) != 1 {
		t.Fatalf("deleted releases: %v", deleted)
	}
}
func TestGitHubClientCreatePayload(t *testing.T) {
	tests := []struct {
		name    string
		opts    []ReleaseOption
		payload string
	}{
		{name: "all", opts: []ReleaseOption{WithReleaseName("title"),
			WithReleaseBody("notes"), WithReleaseTarget("master")},
			payload: `{"body":"notes","draft":false,"name":"title","tag_name":"app-v1",` +
				`"target_commitish":"master"}`},
		{name: "omitted", payload: `{"draft":false,"tag_name":"app-v1"}`},
		{name: "empty", opts: []ReleaseOption{WithReleaseName(""), WithReleaseBody("")},
			payload: `{"body":"","draft":false,"name":"","tag_name":"app-v1"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
				r *http.Request) {
				if r.Method == "GET" {
					w.WriteHeader(404)
					return
				}
				if data, _ := io.ReadAll(r.Body); string(data) != tt.payload {
					t.Errorf("POST payload %s, want %s", data, tt.payload)
				}
				_, _ = io.WriteString(w, `{"id":1}`)
			}))
			defer server.Close()
			c, _ := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("token"),
				WithGitHubAPIBaseURL(server.URL))
			opts := append([]ReleaseOption{WithReleaseTag("app-v1")}, tt.opts...)
			if _, err := c.EnsureRelease(context.Background(), opts...); err != nil {
				t.Fatal(err)
			}
		})
	}
}
func TestGitHubClient_UploadRetry(t *testing.T) {
	file := filepath.Join(t.TempDir(), "asset.bin")
	content := "complete payload"
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		code      int
		truncated bool
		wantErr   bool
		calls     int
	}{
		{name: "rate limited", code: 429, calls: 2},
		{name: "rate exhausted", code: 403, calls: 2},
		{name: "timeout", code: 408, wantErr: true, calls: 1},
		{name: "server error", code: 500, wantErr: true, calls: 1},
		{name: "bad gateway", code: 502, wantErr: true, calls: 1},
		{name: "unavailable", code: 503, wantErr: true, calls: 1},
		{name: "gateway timeout", code: 504, wantErr: true, calls: 1},
		{name: "unreadable error", code: 500, truncated: true, wantErr: true, calls: 1},
	} {
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replace=%t", tt.name, replace), func(t *testing.T) {
				calls := 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,
					r *http.Request) {
					if r.Method == http.MethodGet {
						_, _ = io.WriteString(w, `[]`)
						return
					}
					calls++
					data, err := io.ReadAll(r.Body)
					if err != nil || string(data) != content ||
						r.Method != http.MethodPost ||
						r.ContentLength != int64(len(content)) ||
						r.Header.Get("Content-Type") != "application/octet-stream" {
						t.Errorf("upload %d %q len %d err %v", calls, data, r.ContentLength, err)
					}
					if calls == 1 {
						if tt.code == 403 {
							w.Header().Set("X-RateLimit-Remaining", "0")
						}
						if tt.truncated {
							w.Header().Set("Content-Length", "100")
						}
						w.WriteHeader(tt.code)
						_, _ = io.WriteString(w, "upload response failed")
						return
					}
					if tt.wantErr {
						w.WriteHeader(422)
						_, _ = io.WriteString(w, assetConflictResponse)
						return
					}
					_, _ = io.WriteString(w, `{"id":1}`)
				}))
				t.Cleanup(server.Close)
				c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"),
					WithGitHubAPIBaseURL(server.URL), WithGitHubUploadBaseURL(server.URL),
					WithGitHubBackoff(fastBackoff()), WithGitHubStderr(io.Discard),
					WithGitHubNoProgressBar(true))
				if err != nil {
					t.Fatal(err)
				}
				got, err := c.UploadAsset(context.Background(), WithAssetRelease(1),
					WithAssetPath(file), WithAssetReplace(replace))
				if (err != nil) != tt.wantErr || calls != tt.calls {
					t.Fatalf("UploadAsset() = %+v, error %v, calls %d, want %d",
						got, err, calls, tt.calls)
				}
				if !tt.wantErr {
					if got == nil || got.ID != 1 {
						t.Fatalf("uploaded asset = %+v, want ID 1", got)
					}
					return
				}
				if got != nil {
					t.Fatalf("ambiguous upload returned asset %+v", got)
				}
				var api *GitHubAPIError
				if tt.truncated {
					if !strings.Contains(err.Error(), "read GitHub error") {
						t.Fatalf("unreadable response error = %v", err)
					}
				} else if !errors.As(err, &api) || api.StatusCode != tt.code {
					t.Fatalf("upload error = %v, want status %d", err, tt.code)
				}
			})
		}
	}
}
func Test_githubRateLimit(t *testing.T) {
	oldNow, oldWait := githubNow, retryWait
	t.Cleanup(func() { githubNow, retryWait = oldNow, oldWait })
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	githubNow = func() time.Time { return now }
	future := now.Add(time.Minute)
	date := future.Format(http.TimeFormat)
	reset := fmt.Sprint(future.Unix())
	const longest = time.Duration(1<<63 - 1)
	for _, tt := range []struct {
		after, remaining, reset string
		limited                 bool
		wait                    time.Duration
	}{
		{"", "5", "", false, 0}, {"60", "5", "", true, time.Minute},
		{"soon", "", "", false, 0}, {"soon", "0", reset, true, time.Minute},
		{"0\u00a0", "0", reset, true, time.Minute},
		{"\u00a0" + date, "5", "", false, 0},
		{"", "\u00a0" + "0", reset, false, 0}, {"", "0\u00a0", reset, false, 0},
		{"", "0", "\u00a0" + reset, true, 0}, {"", "0", reset + "\u00a0", true, 0},
		{"", "\t0 ", " " + reset + "\t", true, time.Minute},
		{"0", "0", reset, true, 0}, {now.Format(http.TimeFormat), "0", reset, true, 0},
		{date, "0", "0", true, time.Minute}, {"", " 0 ", reset, true, time.Minute},
		{"", "0", "", true, 0}, {"", "0", "-5", true, 0}, {"", "0", "past", true, 0},
		{"", "0", "123", true, 0}, {"", "0", "18446744073709551615", true, longest},
		{"", "0", "9223371974719179008", true, longest},
		{"", "0", "999999999999999999999", true, longest},
		{"", "0", fmt.Sprint(now.Unix() + 9223372036), true, 9223372036 * time.Second},
		{"", "0", fmt.Sprint(now.Unix() + 9223372037), true, longest},
	} {
		h := http.Header{"Retry-After": {tt.after}, "X-Ratelimit-Remaining": {tt.remaining},
			"X-Ratelimit-Reset": {tt.reset}}
		got, wait := githubRateLimit(h)
		if got != tt.limited || wait != tt.wait {
			t.Errorf("%v: got %t, %s; want %t, %s", h, got, wait, tt.limited, tt.wait)
		}
	}
	for _, tt := range []struct {
		after, remaining, reset string
		code, calls             int
	}{
		{date, "", "", 429, 2}, {"soon", "0", reset, 403, 2},
		{"0\u00a0", "0", reset, 403, 2}, {"", "0\u00a0", reset, 403, 1},
		{"Tue, 22 Dec 2026 12:00:00.500 GMT", "", "", 403, 1},
		{"Tue, 22 Dec 2026 12:00:00,500 GMT", "0", reset, 403, 2},
		{"soon", "5", "", 403, 1}, {"", "0", "18446744073709551615", 403, 1},
	} {
		t.Run(fmt.Sprintf("%d %s %s", tt.code, tt.after, tt.reset), func(t *testing.T) {
			body := strings.NewReader("slow down")
			calls, clocks, waits := 0, 0, 0
			githubNow = func() time.Time {
				clocks++
				if body.Len() != 0 {
					t.Error("clock read before error body")
				}
				return now
			}
			retryWait = func(_ context.Context, d time.Duration) error {
				waits++
				if d != time.Minute+time.Millisecond {
					t.Errorf("delay %s", d)
				}
				return nil
			}
			rt := testRoundTrip(func(*http.Request) (*http.Response, error) {
				calls++
				if calls > 1 {
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				}
				h := http.Header{"Retry-After": {tt.after}, "X-Ratelimit-Reset": {tt.reset},
					"X-Ratelimit-Remaining": {tt.remaining}}
				return &http.Response{StatusCode: tt.code, Header: h, Body: io.NopCloser(body)}, nil
			})
			var stderr bytes.Buffer
			backoff := fastBackoff()
			backoff.MaxRetriesTime = 2 * time.Minute
			c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubAnonymous(true),
				WithGitHubHTTPClient(&http.Client{Transport: rt}), WithGitHubBackoff(backoff),
				WithGitHubStderr(&stderr))
			if err != nil {
				t.Fatal(err)
			}
			err = c.CheckRepository(context.Background())
			if calls != tt.calls || clocks != 1 || waits != tt.calls-1 {
				t.Errorf("calls %d, clocks %d, waits %d", calls, clocks, waits)
			}
			if tt.calls == 1 {
				if !isGitHubStatus(err, tt.code) {
					t.Errorf("status: %v", err)
				}
			} else if err != nil || !strings.Contains(stderr.String(), "sleep 1m0.001s,") {
				t.Errorf("err %v, log %q", err, stderr.String())
			}
		})
	}
}
func Test_getPages(t *testing.T) {
	t.Run("next after redirect", func(t *testing.T) {
		mux := http.NewServeMux()
		const renamed = "/repositories/1/releases"
		mux.HandleFunc(renamed, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery == "page=2" {
				_, _ = io.WriteString(w, `[{"id":2}]`)
				return
			}
			w.Header().Add("Link", `</prev>; rel=prev`)
			w.Header().Add("Link", `<?page=2>; title="a,b;c"; REL="last NEXT"`)
			_, _ = io.WriteString(w, `[{"id":1}]`)
		})
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "per_page=100" {
				http.NotFound(w, r)
				return
			}
			http.Redirect(w, r, renamed, http.StatusMovedPermanently)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()
		c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"),
			WithGitHubAPIBaseURL(srv.URL), WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}))
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListAssets(context.Background(), WithAssetRelease(1))
		if err != nil || len(got) != 2 || got[0].ID != 1 || got[1].ID != 2 {
			t.Fatalf("assets %+v, error %v", got, err)
		}
	})
	t.Run("origin before redirect", func(t *testing.T) {
		otherHandler := func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/rename" || r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected request at %s or leaked credentials", r.URL.Path)
			}
			w.Header().Set("Link", `</page>; rel="next"`)
			_, _ = io.WriteString(w, `[]`)
		}
		other := httptest.NewServer(http.HandlerFunc(otherHandler))
		defer other.Close()
		for _, redirect := range []bool{false, true} {
			handler := func(w http.ResponseWriter, r *http.Request) {
				if redirect {
					http.Redirect(w, r, other.URL+"/rename", http.StatusMovedPermanently)
					return
				}
				w.Header().Set("Link", "<"+other.URL+`/page>; rel="next"`)
				_, _ = io.WriteString(w, `[]`)
			}
			srv := httptest.NewServer(http.HandlerFunc(handler))
			t.Cleanup(srv.Close)
			c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubToken("t"),
				WithGitHubAPIBaseURL(srv.URL), WithGitHubBackoff(fastBackoff()),
				WithGitHubStderr(io.Discard))
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.ListAssets(context.Background(), WithAssetRelease(1))
			if err == nil || !strings.Contains(err.Error(), "next") || got != nil {
				t.Errorf("redirect %t: got %+v, error %v", redirect, got, err)
			}
		}
	})
	t.Run("next entries", func(t *testing.T) {
		for _, link := range []string{`</n>; rel=next`, `</n>; REL="last next"`,
			`</n>; title="a,b;c"; rel="next"`, `</old>; title=a/b; rel="next", </n>; rel=next`,
			`</old>; x="broken, </n>; rel=next`, "</old>; x=\"\xff\"; rel=next, </n>; rel=next"} {
			c := githubSequence(t, []apiStep{
				{method: "GET", path: releasePath, body: `[1]`, link: link},
				{method: "GET", path: "/n", body: `[2]`},
			})
			items, err := getPages[int](context.Background(), c, c.endpoint(""))
			if err != nil || !reflect.DeepEqual(items, []int{1, 2}) {
				t.Errorf("%q: %v, %v", link, items, err)
			}
		}
	})
	t.Run("bad query stops pagination", func(t *testing.T) {
		calls := 0
		rt := testRoundTrip(func(*http.Request) (*http.Response, error) {
			calls++
			link := `<?cursor=private%ZZ>; rel=next, </good>; rel=next`
			return &http.Response{StatusCode: 200, Header: http.Header{"Link": {link}},
				Body: io.NopCloser(strings.NewReader(`[{"id":1}]`))}, nil
		})
		c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubAnonymous(true),
			WithGitHubHTTPClient(&http.Client{Transport: rt}), WithGitHubBackoff(fastBackoff()),
			WithGitHubStderr(io.Discard))
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.ListAssets(context.Background(), WithAssetRelease(1))
		if err == nil || !strings.Contains(err.Error(), "next") || calls != 1 ||
			got != nil || strings.Contains(err.Error(), "private") {
			t.Errorf("calls %d, assets %+v, error %v", calls, got, err)
		}
	})
	t.Run("bad next stops draft lookup", func(t *testing.T) {
		c := githubSequence(t, []apiStep{{method: "GET", path: releasePath + "?per_page=100",
			body: `[{"id":1,"tag_name":"v","draft":true}]`,
			link: `<https://[>; rel="next", </good>; rel=next`}})
		rel, err := c.FindRelease(context.Background(), WithReleaseTag("v"),
			WithReleaseDraft(true))
		if err == nil || rel != nil {
			t.Errorf("partial result %+v, error %v", rel, err)
		}
	})
	type args struct {
		ctx   context.Context
		steps []apiStep
		next  string
	}
	ctx := context.Background()
	tests := []struct {
		name    string
		args    args
		want    []int
		wantErr bool
	}{
		{name: "pages", args: args{ctx, []apiStep{
			{method: "GET", path: releasePath + "?per_page=100", body: `[1]`,
				link: `<` + releasePath + `?page=2>; rel="next"`},
			{method: "GET", path: releasePath + "?page=2", body: `[2,3]`},
		}, "?per_page=100"}, want: []int{1, 2, 3}},
		{name: "empty", args: args{ctx, []apiStep{
			{method: "GET", path: releasePath + "?per_page=100", body: `[]`},
		}, "?per_page=100"}},
		{name: "request error", args: args{ctx, []apiStep{
			{method: "GET", path: releasePath + "?per_page=100", body: "broken"},
		}, "?per_page=100"}, wantErr: true},
		{name: "self loop", args: args{ctx, []apiStep{
			{method: "GET", path: releasePath + "?per_page=100", body: `[1]`,
				link: `<` + releasePath + `?per_page=100>; rel="next"`},
		}, "?per_page=100"}, wantErr: true},
		{name: "cycle", args: args{ctx, []apiStep{
			{method: "GET", path: releasePath + "?per_page=100", body: `[1]`,
				link: `<` + releasePath + `?page=2>; rel="next"`},
			{method: "GET", path: releasePath + "?page=2", body: `[2]`,
				link: `<` + releasePath + `?per_page=100>; rel="next"`},
		}, "?per_page=100"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := githubSequence(t, tt.args.steps)
			got, err := getPages[int](tt.args.ctx, c, c.endpoint(tt.args.next))
			if (err != nil) != tt.wantErr {
				t.Fatalf("getPages() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("getPages() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGitHubClient_CheckRepository(t *testing.T) {
	t.Run("credentials in next", func(t *testing.T) {
		calls := 0
		rt := testRoundTrip(func(*http.Request) (*http.Response, error) {
			calls++
			link := `<https://private@api.github.com/n>; rel=next`
			return &http.Response{StatusCode: 200, Body: http.NoBody,
				Header: http.Header{"Link": {link}}}, nil
		})
		c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubAnonymous(true),
			WithGitHubHTTPClient(&http.Client{Transport: rt}), WithGitHubBackoff(fastBackoff()))
		if err != nil {
			t.Fatal(err)
		}
		err = c.CheckRepository(context.Background())
		if err == nil || strings.Contains(err.Error(), "private") || calls != 1 {
			t.Errorf("error %v, requests %d", err, calls)
		}
	})
	type args struct {
		ctx   context.Context
		steps []apiStep
	}
	ctx := context.Background()
	repoPath := "/repos/owner/repo"
	tests := []struct {
		name       string
		args       args
		wantStatus int
	}{
		{name: "readable", args: args{ctx, []apiStep{
			{method: "GET", path: repoPath, body: `{"full_name":"owner/repo"}`},
		}}},
		{name: "not found", args: args{ctx, []apiStep{
			{method: "GET", path: repoPath, body: `{"message":"Not Found"}`, status: 404},
		}}, wantStatus: 404},
		{name: "forbidden", args: args{ctx, []apiStep{
			{method: "GET", path: repoPath, body: `{"message":"Forbidden"}`, status: 403},
		}}, wantStatus: 403},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := githubSequence(t, tt.args.steps)
			err := c.CheckRepository(tt.args.ctx)
			if tt.wantStatus == 0 {
				if err != nil {
					t.Fatalf("CheckRepository() error = %v, want nil", err)
				}
				return
			}
			var api *GitHubAPIError
			if !errors.As(err, &api) || api.StatusCode != tt.wantStatus ||
				!strings.Contains(err.Error(), "owner/repo") {
				t.Errorf("CheckRepository() error = %v, want API %d naming the repository",
					err, tt.wantStatus)
			}
		})
	}
}

func TestGitHubClient_setHeaders(t *testing.T) {
	type args struct {
		accept string
		token  string
	}
	tests := []struct {
		name        string
		args        args
		wantAuth    string
		wantAccept  string
		wantVersion string
	}{
		{
			name:        "with token sets bearer auth",
			args:        args{accept: githubAcceptV3, token: "abc"},
			wantAuth:    "Bearer abc",
			wantAccept:  githubAcceptV3,
			wantVersion: githubAPIVersion,
		},
		{
			name:        "without token omits auth header",
			args:        args{accept: "application/octet-stream", token: ""},
			wantAuth:    "",
			wantAccept:  "application/octet-stream",
			wantVersion: githubAPIVersion,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet,
				"http://example", // DevSkim: ignore DS137138
				nil)
			(&GitHubClient{token: tt.args.token}).setHeaders(req, tt.args.accept)
			if got := req.Header.Get("Authorization"); got != tt.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tt.wantAuth)
			}
			if got := req.Header.Get("Accept"); got != tt.wantAccept {
				t.Errorf("Accept = %q, want %q", got, tt.wantAccept)
			}
			if got := req.Header.Get("X-GitHub-Api-Version"); got != tt.wantVersion {
				t.Errorf("X-GitHub-Api-Version = %q, want %q", got, tt.wantVersion)
			}
		})
	}
}

// fetchClient returns a client for srv that does not retry.
func fetchClient(t *testing.T, srv *httptest.Server, stderr io.Writer) *GitHubClient {
	t.Helper()
	c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubAnonymous(true),
		WithGitHubAPIBaseURL(srv.URL), WithGitHubHTTPClient(srv.Client()),
		WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}),
		WithGitHubNoProgressBar(true), WithGitHubStderr(stderr))
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}
	return c
}

func TestGitHubClient_FetchRelease(t *testing.T) {
	ctx := context.Background()
	payload := []byte("method payload")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	// serve answers lookups of path with a release holding a.bin and its digest.
	serve := func(t *testing.T, path string) *httptest.Server {
		srv, _ := lookupServer(t, payload, func(w http.ResponseWriter,
			r *http.Request) {
			if r.URL.Path != path {
				t.Errorf("lookup path = %s, want %s", r.URL.Path, path)
			}
			writeRelease(w, r, "a.bin", digest)
		})
		return srv
	}
	t.Run("missing asset", func(t *testing.T) {
		srv, lookups := lookupServer(t, payload, func(http.ResponseWriter,
			*http.Request) {
			t.Error("FetchRelease looked up a release without an asset")
		})
		_, err := fetchClient(t, srv, io.Discard).FetchRelease(ctx)
		if !errors.Is(err, ErrMissingOption) ||
			!strings.Contains(err.Error(), "FetchRelease: asset") || lookups.Load() != 0 {
			t.Errorf("FetchRelease() error = %v, %d lookups, want missing asset",
				err, lookups.Load())
		}
	})
	t.Run("latest release with options", func(t *testing.T) {
		srv := serve(t, "/repos/o/r/releases/latest")
		dir := t.TempDir()
		path, err := fetchClient(t, srv, io.Discard).FetchRelease(ctx,
			WithFetchAsset("a.bin"), WithFetchDestDir(dir), WithFetchFileMode(0o600),
			WithFetchCIMode(false), WithFetchStallTimeout(-1), WithFetchStallLimit(1))
		if err != nil {
			t.Fatalf("FetchRelease() error = %v", err)
		}
		info, err := os.Stat(path)
		if path != filepath.Join(dir, "a.bin") || err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("FetchRelease() = %s, stat %v, want %s with mode 0600", path, err,
				filepath.Join(dir, "a.bin"))
		}
	})
	t.Run("tagged release", func(t *testing.T) {
		srv := serve(t, "/repos/o/r/releases/tags/v2")
		path, err := fetchClient(t, srv, io.Discard).FetchRelease(ctx,
			WithFetchTag("v2"), WithFetchAsset("a.bin"), WithFetchDestDir(t.TempDir()))
		if err != nil {
			t.Fatalf("FetchRelease() error = %v", err)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != string(payload) {
			t.Errorf("downloaded %q, %v, want %q", got, err, payload)
		}
	})
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("matching local file, skip verify %v", skip),
			func(t *testing.T) {
				srv := serve(t, "/repos/o/r/releases/latest")
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "a.bin"), payload,
					0o644); err != nil {
					t.Fatalf("seed: %v", err)
				}
				var stdout bytes.Buffer
				_, err := fetchClient(t, srv, io.Discard).FetchRelease(ctx,
					WithFetchAsset("a.bin"), WithFetchDestDir(dir),
					WithFetchSkipVerify(skip), WithFetchStdout(&stdout))
				if err != nil {
					t.Fatalf("FetchRelease() error = %v", err)
				}
				if got := strings.Contains(stdout.String(), "up to date"); got == skip {
					t.Errorf("stdout = %q, want skip message only without skip verify",
						stdout.String())
				}
			})
	}
	t.Run("lookup failure falls back", func(t *testing.T) {
		srv, _ := lookupServer(t, payload, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
		dir := t.TempDir()
		existing := filepath.Join(dir, "a.bin")
		if err := os.WriteFile(existing, []byte("cached"), 0o644); err != nil {
			t.Fatalf("seed: %v", err)
		}
		var stderr bytes.Buffer
		path, err := fetchClient(t, srv, &stderr).FetchRelease(ctx,
			WithFetchAsset("a.bin"), WithFetchDestDir(dir), WithFetchFallback(true))
		if err != nil || path != existing ||
			!strings.Contains(stderr.String(), "API unavailable, using existing binary") {
			t.Errorf("FetchRelease() = %s, %v, stderr %q, want fallback to %s", path, err,
				stderr.String(), existing)
		}
	})
}

func TestGitHubClient_releaseAsset(t *testing.T) {
	release := func(tag string, assets ...map[string]any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": tag,
				"assets": assets})
		}
	}
	asset := map[string]any{
		"name":   "asset.bin",
		"url":    "http://example/asset", // DevSkim: ignore DS137138
		"digest": "sha256:abc",
	}
	plain := map[string]any{
		"name": "asset.bin",
		"url":  "http://example/asset", // DevSkim: ignore DS137138
	}
	other := map[string]any{
		"name": "other.bin",
		"url":  "http://example/asset", // DevSkim: ignore DS137138
	}
	mux := http.NewServeMux()
	mux.Handle("/latest/repos/o/r/releases/latest", release("v1", asset))
	mux.Handle("/tagged/repos/o/r/releases/tags/v9", release("v9", other, plain))
	mux.Handle("/missing/repos/o/r/releases/latest", release("v1", other))
	mux.HandleFunc("/bad-json/repos/o/r/releases/latest",
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not-json"))
		})
	mux.HandleFunc("/not-found/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close() // closed server -> connection refused

	tests := []struct {
		name, api, tag string
		want           *ghAsset
		errSub         string
	}{
		{name: "latest release", api: srv.URL + "/latest", want: &ghAsset{
			Name: "asset.bin", URL: "http://example/asset", // DevSkim: ignore DS137138
			Digest: "sha256:abc"}},
		{name: "tagged release without digest", api: srv.URL + "/tagged", tag: "v9",
			want: &ghAsset{Name: "asset.bin",
				URL: "http://example/asset"}}, // DevSkim: ignore DS137138
		{name: "asset not in release", api: srv.URL + "/missing",
			errSub: `fetch release metadata: asset "asset.bin" not found in ` +
				`release latest of o/r`},
		{name: "error status quotes body", api: srv.URL + "/not-found",
			errSub: "fetch release metadata: GitHub API 404: nope"},
		{name: "invalid json", api: srv.URL + "/bad-json",
			errSub: "fetch release metadata: decode GitHub response"},
		{name: "transport error", api: closed.URL,
			errSub: "fetch release metadata: GitHub request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := NewGitHubClient(WithGitHubRepo("o/r"), WithGitHubAnonymous(true),
				WithGitHubAPIBaseURL(tt.api), WithGitHubHTTPClient(srv.Client()),
				WithGitHubBackoff(BackoffOptions{MaxRetriesTime: -1}),
				WithGitHubStderr(io.Discard))
			if err != nil {
				t.Fatalf("NewGitHubClient: %v", err)
			}
			got, err := c.releaseAsset(context.Background(), tt.tag, "asset.bin")
			if tt.errSub != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errSub) {
					t.Errorf("releaseAsset() error = %v, want substring %q", err, tt.errSub)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("releaseAsset() = %+v, %v, want %+v", got, err, tt.want)
			}
		})
	}
}
