package alert

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

var ctx = context.Background()

func testConfig(t *testing.T, sink string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`
owner: jgchn
connections:
  github:
    adapter: github
    repos: [inference-sim/inference-sim]
llm: { base_url: http://litellm }
images: { agent: a, sandbox: s }
alerts: { sink: ` + sink + `, github_issue: "jgchn/jingles#1" }
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSlackPostsTheMessageAndRetries(t *testing.T) {
	var got []string
	status := []int{503, 429, 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body["message"])
		code := status[0]
		status = status[1:]
		if code == 429 {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(code)
	}))
	defer srv.Close()
	var slept []time.Duration
	cfg := testConfig(t, "slack")
	s := &Sink{
		Config:     func() *config.Config { return cfg },
		WebhookURL: func() (string, error) { return srv.URL + "/triggers/secret", nil },
		Sleep:      func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil },
	}
	if err := s.Send(ctx, core.Alert{Kind: "ready", Text: "Ready to merge", URL: "https://github.com/o/r/pull/1"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "Ready to merge https://github.com/o/r/pull/1" {
		t.Errorf("messages = %q", got)
	}
	if len(slept) != 2 || slept[0] != backoff || slept[1] != 7*time.Second {
		t.Errorf("slept = %v", slept)
	}
}

func TestSlackErrorsNeverShowTheURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }))
	defer srv.Close()
	cfg := testConfig(t, "slack")
	hook := srv.URL + "/triggers/T0/secretpath"
	s := &Sink{Config: func() *config.Config { return cfg }, WebhookURL: func() (string, error) { return hook, nil }}
	err := s.Send(ctx, core.Alert{Kind: "x", Text: "hi"})
	if err == nil || strings.Contains(err.Error(), "secretpath") {
		t.Errorf("404: %v", err)
	}
	// A transport error names the URL in net/http; it must not reach the message.
	srv.Close()
	s.Sleep = func(context.Context, time.Duration) error { return nil }
	err = s.Send(ctx, core.Alert{Kind: "x", Text: "hi"})
	if err == nil || strings.Contains(err.Error(), "secretpath") || strings.Contains(err.Error(), srv.URL) {
		t.Errorf("transport error: %v", err)
	}
}

type fakeGitHub struct {
	reqs []core.RESTRequest
}

func (f *fakeGitHub) REST(_ context.Context, r core.RESTRequest) (*core.Response, error) {
	f.reqs = append(f.reqs, r)
	return &core.Response{Status: 201}, nil
}

func (f *fakeGitHub) GraphQL(context.Context, core.GraphQLRequest) (*core.Response, error) {
	return nil, errors.New("unused")
}

func TestGitHubCommentsOnTheIssue(t *testing.T) {
	cfg := testConfig(t, "github")
	gh := &fakeGitHub{}
	s := &Sink{Config: func() *config.Config { return cfg }, GitHub: gh}
	if err := s.Send(ctx, core.Alert{Kind: "blocked", Text: "Fixer blocked"}); err != nil {
		t.Fatal(err)
	}
	if len(gh.reqs) != 1 || gh.reqs[0].Path != "/repos/jgchn/jingles/issues/1/comments" ||
		gh.reqs[0].Token != core.TokenWrite || !strings.Contains(string(gh.reqs[0].Body), "Fixer blocked") {
		t.Errorf("requests = %+v", gh.reqs)
	}
	// Without a token the alert is dropped, not an error.
	s.GitHub = nil
	if err := s.Send(ctx, core.Alert{Kind: "blocked", Text: "x"}); err != nil {
		t.Errorf("no token: %v", err)
	}
}

func TestFormatKeepsTheURL(t *testing.T) {
	url := "https://github.com/o/r/pull/1"
	if got := Format(core.Alert{Text: "Ready", URL: url}); got != "Ready "+url {
		t.Errorf("Format = %q", got)
	}
	if got := Format(core.Alert{Text: "See " + url, URL: url}); got != "See "+url {
		t.Errorf("a URL in the text is not repeated: %q", got)
	}
	long := Format(core.Alert{Text: strings.Repeat("x", 2*maxMessage), URL: url})
	if !strings.HasSuffix(long, "... "+url) || len(long) > maxMessage+len(url)+4 {
		t.Errorf("a long detail cut the URL off: ...%q", long[len(long)-60:])
	}
}

func TestNoneOnlyLogs(t *testing.T) {
	cfg := testConfig(t, "none")
	s := &Sink{Config: func() *config.Config { return cfg }}
	if err := s.Send(ctx, core.Alert{Kind: "x", Text: "y"}); err != nil {
		t.Error(err)
	}
}

type recordSink struct {
	sent []core.Alert
	err  error
}

func (r *recordSink) Send(_ context.Context, a core.Alert) error {
	if r.err != nil {
		return r.err
	}
	r.sent = append(r.sent, a)
	return nil
}

func TestLimitedSendsOneOfAKindPerHour(t *testing.T) {
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := core.NewFakeClock(time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC))
	sink := &recordSink{err: io.ErrUnexpectedEOF}
	l := &Limited{Sink: sink, Store: st, Clock: clock}
	// A failed send does not stamp the kind.
	if err := l.Send(ctx, core.Alert{Kind: "github"}); err == nil {
		t.Fatal("sink error swallowed")
	}
	sink.err = nil
	l.Send(ctx, core.Alert{Kind: "github", Text: "1"})
	l.Send(ctx, core.Alert{Kind: "github", Text: "2"})
	l.Send(ctx, core.Alert{Kind: "run_failed", Text: "3"})
	clock.Advance(RateLimit)
	l.Send(ctx, core.Alert{Kind: "github", Text: "4"})
	var texts []string
	for _, a := range sink.sent {
		texts = append(texts, a.Text)
	}
	if strings.Join(texts, ",") != "1,3,4" {
		t.Errorf("sent = %v", texts)
	}
}
