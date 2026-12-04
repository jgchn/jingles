package github

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

func TestTokens(t *testing.T) {
	f := newFake(t, map[string]any{"/x": []any{}})
	c := newClient(t, f)
	for _, tc := range []struct {
		token core.Token
		auth  string
	}{
		{core.TokenWrite, "Bearer wtok"},
		{core.TokenRead, "Bearer rtok"},
		{core.TokenPublic, ""}, // no public token: anonymous
	} {
		if _, err := c.REST(context.Background(), core.RESTRequest{Token: tc.token, Method: "POST", Path: "/x"}); err != nil {
			t.Fatal(err)
		}
		reqs := f.requests()
		got := reqs[len(reqs)-1].Header
		if got.Get("Authorization") != tc.auth || got.Get("X-GitHub-Api-Version") != apiVersion {
			t.Errorf("%s: headers %v", tc.token, got)
		}
	}

	noRead := newClient(t, f, func(o *Options) { o.Tokens.Read = "" })
	if _, err := noRead.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: "/x"}); err == nil || !strings.Contains(err.Error(), "no read token") {
		t.Errorf("missing read token: %v", err)
	}
	if _, err := noRead.REST(context.Background(), core.RESTRequest{Token: "admin", Path: "/x"}); err == nil {
		t.Error("unknown token accepted")
	}
	before := len(f.requests())
	for _, bad := range []string{"x", "//evil.example/x", "https://evil.example/x"} {
		if _, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: bad}); err == nil {
			t.Errorf("path %q accepted", bad)
		}
	}
	if len(f.requests()) != before {
		t.Error("a bad path was sent")
	}
}

func TestTokensFromEnv(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "w")
	t.Setenv("GITHUB_READ_TOKEN", "r")
	t.Setenv("GITHUB_PUBLIC_TOKEN", "")
	if got := TokensFromEnv(); got != (Tokens{Write: "w", Read: "r"}) {
		t.Errorf("TokensFromEnv = %+v", got)
	}
}

func TestConditionalGet(t *testing.T) {
	tag := `"v1"`
	f := newFake(t, map[string]any{
		"/r": etagged(func() string { return tag }, func() any { return map[string]any{"tag": tag} }),
	})
	c := newClient(t, f)
	get := func(h http.Header) *core.Response {
		resp, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: "/r", Header: h})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	first := get(nil)
	second := get(nil)
	if second.Status != 200 || string(second.Body) != string(first.Body) {
		t.Errorf("cached answer = %d %s", second.Status, second.Body)
	}
	tag = `"v2"`
	if third := get(nil); !strings.Contains(string(third.Body), "v2") {
		t.Errorf("changed answer = %s", third.Body)
	}
	// A caller's own If-None-Match is passed through and its 304 returned as is.
	if own := get(http.Header{"If-None-Match": {`"v2"`}}); own.Status != http.StatusNotModified {
		t.Errorf("own If-None-Match: %d", own.Status)
	}
	var sent []string
	for _, r := range f.requests() {
		sent = append(sent, r.Header.Get("If-None-Match"))
	}
	if strings.Join(sent, ",") != `,"v1","v1","v2"` {
		t.Errorf("If-None-Match sent = %q", sent)
	}
	// Tokens have their own cache entries.
	get(nil)
	if _, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenWrite, Path: "/r"}); err != nil {
		t.Fatal(err)
	}
	if reqs := f.requests(); reqs[len(reqs)-1].Header.Get("If-None-Match") != "" {
		t.Error("the write token reused the read token's ETag")
	}
}

func TestRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		headers []string
		wait    time.Duration
	}{
		{"primary", 403, []string{"X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "1030"}, 31 * time.Second},
		{"secondary", 403, []string{"Retry-After", "5"}, 5 * time.Second},
		{"too many requests", 429, nil, time.Minute},
		{"reset passed", 403, []string{"X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "900"}, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t, map[string]any{"/x": sequence(status(tc.status, tc.headers...), jsonBody([]any{}))})
			c := newClient(t, f)
			resp, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Method: "POST", Path: "/x"})
			if err != nil || resp.Status != 200 {
				t.Fatalf("REST = %v, %v", resp, err)
			}
			if len(c.slept) != 1 || c.slept[0] != tc.wait {
				t.Errorf("slept %v, want [%v]", c.slept, tc.wait)
			}
		})
	}
}

func TestRateLimitGivesUp(t *testing.T) {
	t.Run("wait too long", func(t *testing.T) {
		f := newFake(t, map[string]any{"/x": status(403, "X-RateLimit-Remaining", "0", "X-RateLimit-Reset", "99999")})
		c := newClient(t, f)
		_, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: "/x"})
		var rl *RateLimitError
		if !errors.As(err, &rl) || rl.Wait < time.Hour || len(c.slept) != 0 || IsForbidden(err) {
			t.Errorf("err = %v, slept %v", err, c.slept)
		}
	})
	t.Run("anonymous with no wait allowed", func(t *testing.T) {
		f := newFake(t, map[string]any{"/x": status(403, "X-RateLimit-Remaining", "0")})
		c := newClient(t, f, func(o *Options) { o.MaxWait = time.Nanosecond })
		_, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenPublic, Path: "/x"})
		var rl *RateLimitError
		if !errors.As(err, &rl) || len(c.slept) != 0 || f.count("/x") != 1 {
			t.Errorf("err = %v, slept %v, calls %d", err, c.slept, f.count("/x"))
		}
	})
	t.Run("still limited on the last attempt", func(t *testing.T) {
		f := newFake(t, map[string]any{"/x": status(429, "Retry-After", "1")})
		c := newClient(t, f)
		_, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: "/x"})
		var rl *RateLimitError
		if !errors.As(err, &rl) || f.count("/x") != maxAttempts || len(c.slept) != maxAttempts-1 {
			t.Errorf("err = %v, calls %d, slept %v", err, f.count("/x"), c.slept)
		}
	})
	t.Run("a plain 403 is no rate limit", func(t *testing.T) {
		f := newFake(t, map[string]any{"/x": status(403)})
		c := newClient(t, f)
		resp, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: "/x"})
		if err != nil || resp.Status != 403 || len(c.slept) != 0 {
			t.Errorf("REST = %v, %v, slept %v", resp, err, c.slept)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRetries(t *testing.T) {
	t.Run("GET retries transport errors and 5xx", func(t *testing.T) {
		calls := 0
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			switch calls {
			case 1:
				return nil, errors.New("connection reset")
			case 2:
				return &http.Response{StatusCode: 503, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("[]"))}, nil
		})
		c := newClient(t, newFake(t, nil), func(o *Options) { o.HTTP = &http.Client{Transport: rt} })
		resp, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: "/x"})
		if err != nil || resp.Status != 200 || calls != 3 {
			t.Fatalf("REST = %v, %v after %d calls", resp, err, calls)
		}
		if len(c.slept) != 2 || c.slept[0] != time.Second || c.slept[1] != 2*time.Second {
			t.Errorf("slept %v", c.slept)
		}
	})
	t.Run("POST is never retried", func(t *testing.T) {
		f := newFake(t, map[string]any{"/x": sequence(status(502), status(422))})
		c := newClient(t, f)
		resp, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenWrite, Method: "POST", Path: "/x", Body: []byte(`{}`)})
		if err != nil || resp.Status != 502 || f.count("/x") != 1 {
			t.Errorf("REST = %v, %v after %d calls", resp, err, f.count("/x"))
		}
	})
	t.Run("a persistent 5xx is the answer", func(t *testing.T) {
		f := newFake(t, map[string]any{"/x": status(500)})
		c := newClient(t, f)
		resp, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: "/x"})
		if err != nil || resp.Status != 500 || f.count("/x") != maxAttempts {
			t.Errorf("REST = %v, %v after %d calls", resp, err, f.count("/x"))
		}
		var out any
		var se *StatusError
		if err := c.Get(context.Background(), core.TokenRead, "/x", &out); !errors.As(err, &se) || se.Status != 500 || se.Message != "nope" {
			t.Errorf("Get = %v", err)
		}
	})
	t.Run("a canceled context stops a wait", func(t *testing.T) {
		f := newFake(t, map[string]any{"/x": status(429, "Retry-After", "30")})
		c := newClient(t, f, func(o *Options) { o.Sleep = nil })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.REST(ctx, core.RESTRequest{Token: core.TokenRead, Path: "/x"}); err == nil {
			t.Error("no error")
		}
	})
}

func TestRedirectsAreReturned(t *testing.T) {
	f := newFake(t, map[string]any{"/logs": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://blob.example/log?sig=s", http.StatusFound)
	})})
	c := newClient(t, f)
	resp, err := c.REST(context.Background(), core.RESTRequest{Token: core.TokenRead, Path: "/logs"})
	if err != nil || resp.Status != http.StatusFound || resp.Header.Get("Location") != "https://blob.example/log?sig=s" {
		t.Errorf("REST = %v, %v", resp, err)
	}
}

func TestErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		status            int
		forbidden, absent bool
	}{{401, true, false}, {403, true, false}, {404, false, true}, {422, false, false}} {
		f := newFake(t, map[string]any{"/x": status(tc.status)})
		c := newClient(t, f)
		var out any
		err := c.Get(context.Background(), core.TokenRead, "/x", &out)
		if IsForbidden(err) != tc.forbidden || IsNotFound(err) != tc.absent || len(c.slept) != 0 {
			t.Errorf("%d: err = %v, slept %v", tc.status, err, c.slept)
		}
	}
}
