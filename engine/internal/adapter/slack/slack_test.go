package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/adapter/github/wire"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/host"
	"github.com/jgchn/jingles/engine/internal/proxy"
	"github.com/jgchn/jingles/engine/internal/store"
)

const testConfig = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  github:
    adapter: github
    repos: [o/r]
    actions:
      pr.read: { rest: [{ method: GET, path: "/repos/{repo}/pulls/{number}" }] }
  slack-digest:
    adapter: slack
    secrets: { digest: jingles-slack-digest, team: jingles-slack-team }
    actions:
      slack.post: { webhook: digest }
agents:
  daily-digest:
    slack-digest: { act: [slack.post: { max: 1 }] }
  chatty:
    slack-digest: { act: [slack.post] }
  pr-reviewer:
    github: { read: [pr.read] }
`

// secretPath is the webhook URL's secret part, which must never leave the adapter.
const secretPath = "/services/T0/B0/s3cretpath"

type harness struct {
	t     *testing.T
	st    *store.Store
	p     *proxy.Proxy
	hooks *httptest.Server
	mu    sync.Mutex
	got   []string // each webhook request: path and body
	// answer is the webhook's status and body; 0 means 200.
	status int
	body   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t}
	h.hooks = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.got = append(h.got, r.URL.Path+" "+string(b))
		status, body := h.status, h.body
		h.mu.Unlock()
		if status == 0 {
			status = 200
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(h.hooks.Close)
	raw, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h.st = st
	hosts := host.New(host.Deps{Store: st, Config: func() *config.Config { return raw }})
	// The connection runs as its pod would, posting to the test's webhooks.
	ads := localtest.New(t, func() *config.Config { return raw }, &loopback.Adapters{
		Infos: []adapter.Info{Info, wire.Info},
		Host:  func(conn string) adapter.Host { return hosts.For(conn) },
		Open: func(_ context.Context, adp string, c adapter.Connection) (any, error) {
			if adp != Name {
				return nil, fmt.Errorf("no fake of adapter %s", adp)
			}
			c.Secrets = map[string][]byte{
				"digest": []byte(h.hooks.URL + secretPath),
				"team":   []byte(h.hooks.URL + "/services/T0/B1/other"),
			}
			return open(c, h.hooks.Client(), h.hooks.URL)
		},
	}, nil)
	if err := ads.Config().CheckAgent("daily-digest", "", "", ""); err != nil {
		t.Fatalf("a slack.post grant off the subject's connection: %v", err)
	}
	h.p = proxy.New(proxy.Deps{
		Store: st, Config: ads.Config, Clock: core.SystemClock{},
		API: func(ctx context.Context, name string) (adapter.API, error) {
			if name != "slack-digest" {
				return nil, fmt.Errorf("no connection %s", name)
			}
			hd, err := ads.Conns.Handle(ctx, name)
			if err != nil {
				return nil, err
			}
			api, _ := adapter.As[adapter.API](hd)
			return api, nil
		},
	})
	return h
}

func (h *harness) newRun(agent string) (string, *core.Run) {
	h.t.Helper()
	token := fmt.Sprintf("token-%s-%d", agent, time.Now().UnixNano())
	r := &core.Run{
		Agent: agent, Subject: core.SubjectKey{Origin: "github", Kind: core.KindPR, ID: "o/r#1"},
		Version: "v1", Status: core.RunRunning, TokenHash: core.HashToken(token), CreatedAt: time.Now(),
	}
	if err := h.st.CreateRun(context.Background(), r); err != nil {
		h.t.Fatal(err)
	}
	return token, r
}

func (h *harness) post(token, body string) (int, string) {
	req := httptest.NewRequest("POST", "/slack-digest/post", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.p.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func (h *harness) audit(run *core.Run) []*core.AuditEntry {
	h.t.Helper()
	es, err := h.st.RunAudit(context.Background(), run.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return es
}

func TestPostIsDeliveredCountedAndRefused(t *testing.T) {
	h := newHarness(t)
	token, run := h.newRun("daily-digest")
	code, resp := h.post(token, `{"text": "Daily digest", "blocks": [{"type": "section"}]}`)
	if code != 200 {
		t.Fatalf("post: %d %s", code, resp)
	}
	// The one webhook the action reaches is the default, and the body goes as sent.
	if len(h.got) != 1 || h.got[0] != secretPath+` {"blocks":[{"type":"section"}],"text":"Daily digest"}` {
		t.Errorf("webhook got %q", h.got)
	}
	if es := h.audit(run); len(es) != 1 || es[0].Action != ActionPost || es[0].Outcome != core.AuditOK || es[0].Summary != "post to webhook digest" {
		t.Errorf("audit = %+v", es)
	}

	// max: 1, so a second post is refused before it is sent.
	if code, resp := h.post(token, `{"text": "again"}`); code/100 != 4 || !strings.Contains(resp, "refused") {
		t.Errorf("post over max: %d %s", code, resp)
	}
	// So is a webhook the action does not reach, though the connection has it.
	other, _ := h.newRun("chatty")
	if code, resp := h.post(other, `{"webhook": "team", "text": "hi"}`); code != 403 || !strings.Contains(resp, "posts to webhook digest") {
		t.Errorf("post to team: %d %s", code, resp)
	}
	// An agent without a grant on the connection is refused by the core.
	reviewer, _ := h.newRun("pr-reviewer")
	if code, resp := h.post(reviewer, `{"text": "hi"}`); code != 403 || !strings.Contains(resp, "no grant on slack-digest") {
		t.Errorf("ungranted post: %d %s", code, resp)
	}
	if len(h.got) != 1 {
		t.Errorf("refused posts reached the webhook: %q", h.got)
	}
}

func TestWebhookURLNeverLeaks(t *testing.T) {
	h := newHarness(t)
	// Slack's answer names the URL; so does net/http's error once it is gone.
	h.status, h.body = 404, "no_service at "+h.hooks.URL+secretPath
	token, run := h.newRun("chatty")
	code, resp := h.post(token, `{"text": "hi"}`)
	if code != http.StatusBadGateway || !strings.Contains(resp, "HTTP 404") {
		t.Errorf("failed post: %d %s", code, resp)
	}
	h.hooks.Close()
	code2, resp2 := h.post(token, `{"text": "hi"}`)
	es := h.audit(run)
	if code2 != http.StatusBadGateway || len(es) != 2 || es[0].Outcome != core.AuditFailed || es[1].Outcome != core.AuditUnknown {
		t.Errorf("outcomes: %d %s, audit %+v", code2, resp2, es)
	}
	b, _ := json.Marshal(es)
	for _, s := range []string{resp, resp2, string(b)} {
		if strings.Contains(s, "s3cretpath") || strings.Contains(s, h.hooks.URL) {
			t.Errorf("the webhook URL leaked: %s", s)
		}
	}
}

// Notify, the alert path, retries 429 and 5xx (honoring Retry-After), gives up on
// other 4xx at once, and never names the webhook URL in its errors.
func TestNotifyRetriesAndNeverShowsTheURL(t *testing.T) {
	var got []string
	status := []int{503, 429, 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body["message"])
		code := 404
		if len(status) > 0 {
			code, status = status[0], status[1:]
		}
		if code == 429 {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(code)
		io.WriteString(w, "no_service at "+r.URL.Path)
	}))
	defer srv.Close()
	var slept []time.Duration
	c := &Conn{
		name: "slack-alerts", webhooks: map[string]string{"alerts": srv.URL + secretPath}, http: srv.Client(),
		Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil },
	}
	ctx := context.Background()
	if err := c.Notify(ctx, "alerts", "Ready to merge"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "Ready to merge" || len(slept) != 2 || slept[0] != backoff || slept[1] != 7*time.Second {
		t.Errorf("messages %q, slept %v", got, slept)
	}

	leaks := func(err error) bool {
		return err == nil || strings.Contains(err.Error(), "s3cretpath") || strings.Contains(err.Error(), srv.URL)
	}
	got = nil
	if err := c.Notify(ctx, "alerts", "hi"); leaks(err) || len(got) != 1 {
		t.Errorf("a 404 is not retried and hides the URL: %v after %d tries", err, len(got))
	}
	srv.Close() // net/http's transport error names the URL
	if err := c.Notify(ctx, "alerts", "hi"); leaks(err) {
		t.Errorf("transport error: %v", err)
	}
}
