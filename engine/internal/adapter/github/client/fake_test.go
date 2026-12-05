package ghclient

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter/github/markers"
	"github.com/jgchn/jingles/engine/internal/core"
)

const (
	owner = "jgchn"
	repo  = "inference-sim/inference-sim"
)

var (
	headSHA = strings.Repeat("a", 40)
	t0      = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	prKey   = Ref{Repo: repo, Number: 7}
)

// at is t0 plus h hours, as GitHub writes times.
func at(h int) string { return t0.Add(time.Duration(h) * time.Hour).Format(time.RFC3339) }

func hours(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }

func marker(run int64) string {
	return markers.Marker{Agent: "pr-reviewer", Run: run, Call: 1, SHA: headSHA}.String()
}

func usr(login string) map[string]any { return map[string]any{"login": login, "type": "User"} }
func bot(login string) map[string]any { return map[string]any{"login": login, "type": "Bot"} }

// seen is what the fake recorded of one request.
type seen struct {
	Method string
	URI    string
	Header http.Header
	Body   string
}

// fakeGitHub serves canned answers by path. A route's value is an
// http.HandlerFunc, or any value served as a 200 JSON body. A route keyed by the
// full request URI (path and query) wins over one keyed by the path alone.
type fakeGitHub struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	routes map[string]any
	reqs   []seen
}

func newFake(t *testing.T, routes map[string]any) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{t: t, routes: routes}
	if f.routes == nil {
		f.routes = map[string]any{}
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body)) // handlers may read it too
	f.mu.Lock()
	f.reqs = append(f.reqs, seen{r.Method, r.URL.RequestURI(), r.Header.Clone(), string(body)})
	route, ok := f.routes[r.URL.RequestURI()]
	if !ok {
		route, ok = f.routes[r.URL.Path]
	}
	f.mu.Unlock()
	switch v := route.(type) {
	case nil:
		if !ok {
			f.t.Errorf("unexpected %s %s", r.Method, r.URL.RequestURI())
		}
		http.NotFound(w, r)
	case http.HandlerFunc:
		v(w, r)
	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
}

func (f *fakeGitHub) set(path string, v any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[path] = v
}

func (f *fakeGitHub) requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.reqs...)
}

// count is how many requests went to path (query ignored).
func (f *fakeGitHub) count(path string) int {
	n := 0
	for _, r := range f.requests() {
		if p, _, _ := strings.Cut(r.URI, "?"); p == path {
			n++
		}
	}
	return n
}

// testClient is a client of f whose sleeps are recorded, not slept.
type testClient struct {
	*Client
	clock *core.FakeClock
	slept []time.Duration
}

func newClient(t *testing.T, f *fakeGitHub, edit ...func(*Options)) *testClient {
	t.Helper()
	tc := &testClient{clock: core.NewFakeClock(time.Unix(1000, 0))}
	o := Options{
		Owner:   owner,
		Tokens:  Tokens{Write: "wtok", Read: "rtok"},
		BaseURL: f.srv.URL,
		Clock:   tc.clock,
		Sleep: func(_ context.Context, d time.Duration) error {
			tc.slept = append(tc.slept, d)
			return nil
		},
	}
	for _, e := range edit {
		e(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	tc.Client = c
	return tc
}

// status answers code with GitHub's JSON message and the given headers.
func status(code int, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(code)
		io.WriteString(w, `{"message":"nope"}`)
	}
}

// sequence answers each request with the next handler, repeating the last.
func sequence(hs ...http.HandlerFunc) http.HandlerFunc {
	var mu sync.Mutex
	n := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h := hs[min(n, len(hs)-1)]
		n++
		mu.Unlock()
		h(w, r)
	}
}

// jsonBody answers 200 with v.
func jsonBody(v any, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
}

// etagged answers 304 to a matching If-None-Match and else 200 with body() and
// the ETag etag().
func etagged(etag func() string, body func() any, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tag := etag()
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", tag)
		json.NewEncoder(w).Encode(body())
	}
}
