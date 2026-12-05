package alert

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	ghadapter "github.com/jgchn/jingles/engine/internal/adapter/github"
	"github.com/jgchn/jingles/engine/internal/adapter/slack"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

var ctx = context.Background()

func testConfig(t *testing.T, alerts string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`
owner: jgchn
connections:
  github:
    adapter: github
    repos: [inference-sim/inference-sim]
  slack-alerts:
    adapter: slack
    secrets: { alerts: jingles-slack-alerts }
llm: { base_url: http://litellm }
images: { agent: a, sandbox: s }
alerts: ` + alerts + `
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// toServer sends every request to srv, whatever its URL says, so a real
// hooks.slack.com webhook URL reaches the test's server.
type toServer struct{ srv *httptest.Server }

func (s toServer) RoundTrip(r *http.Request) (*http.Response, error) {
	u, _ := url.Parse(s.srv.URL)
	r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
	return http.DefaultTransport.RoundTrip(r)
}

// open opens connection name of cfg as the controller does, with secrets.
func open(t *testing.T, cfg *config.Config, name string, secrets map[string][]byte, client *http.Client, api ghadapter.API) adapter.Notifier {
	t.Helper()
	adp, c, _ := cfg.AdapterConnection(name)
	c.Secrets = secrets
	var (
		n   adapter.Notifier
		err error
	)
	if adp == slack.Name {
		var sc *slack.Conn
		sc, err = slack.Open(c, client)
		if sc != nil {
			sc.Sleep = func(context.Context, time.Duration) error { return nil }
		}
		n = sc
	} else {
		n, err = ghadapter.New(c, api, ghadapter.Host{})
	}
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPingsGoThroughTheSlackConnection(t *testing.T) {
	var got []string
	status := []int{503, 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, r.URL.Path+" "+body["message"])
		w.WriteHeader(status[0])
		status = status[1:]
	}))
	defer srv.Close()
	cfg := testConfig(t, "{ connection: slack-alerts, webhook: alerts }")
	n := open(t, cfg, "slack-alerts", map[string][]byte{"alerts": []byte("https://hooks.slack.com/triggers/secret\n")},
		&http.Client{Transport: toServer{srv}}, nil)
	s := &Sink{Config: func() *config.Config { return cfg }, Notifier: func(_ context.Context, conn string) (adapter.Notifier, error) {
		if conn != "slack-alerts" {
			t.Errorf("notified through %s", conn)
		}
		return n, nil
	}}
	if err := s.Send(ctx, core.Alert{Kind: "ready", Text: "Ready to merge", URL: "https://github.com/o/r/pull/1"}); err != nil {
		t.Fatal(err)
	}
	if want := "/triggers/secret Ready to merge https://github.com/o/r/pull/1"; len(got) != 2 || got[1] != want {
		t.Errorf("posts = %q, want a retry and then %q", got, want)
	}
}

type fakeGitHub struct {
	ghadapter.API // only REST is called
	reqs          []core.RESTRequest
}

func (f *fakeGitHub) REST(_ context.Context, r core.RESTRequest) (*core.Response, error) {
	f.reqs = append(f.reqs, r)
	return &core.Response{Status: 201}, nil
}

func TestPingsGoThroughTheGitHubConnection(t *testing.T) {
	cfg := testConfig(t, `{ connection: github, issue: "jgchn/jingles#1" }`)
	gh := &fakeGitHub{}
	n := open(t, cfg, "github", nil, nil, gh)
	s := &Sink{Config: func() *config.Config { return cfg }, Notifier: func(context.Context, string) (adapter.Notifier, error) { return n, nil }}
	if err := s.Send(ctx, core.Alert{Kind: "blocked", Text: "Fixer blocked"}); err != nil {
		t.Fatal(err)
	}
	if len(gh.reqs) != 1 || gh.reqs[0].Path != "/repos/jgchn/jingles/issues/1/comments" ||
		gh.reqs[0].Token != core.TokenWrite || !strings.Contains(string(gh.reqs[0].Body), "Fixer blocked") {
		t.Errorf("requests = %+v", gh.reqs)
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

func TestNoConnectionOnlyLogs(t *testing.T) {
	cfg := testConfig(t, "{}")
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
