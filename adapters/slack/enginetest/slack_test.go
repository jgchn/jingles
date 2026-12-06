// Package enginetest runs the Slack adapter behind the controller's api-proxy and
// store (engine/harness), posting to a fake webhook.
package enginetest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/slack/slack"
	"github.com/jgchn/jingles/engine/harness"
)

const testConfig = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  slack-digest:
    adapter: slack
    secrets: { digest: jingles-slack-digest, team: jingles-slack-team }
    actions:
      slack.post: { webhook: digest }
  slack-other:
    adapter: slack
    secrets: { team: jingles-slack-team }
    actions:
      slack.post: { webhook: team }
agents:
  daily-digest:
    slack-digest: { act: [slack.post: { max: 1 }] }
  chatty:
    slack-digest: { act: [slack.post] }
  outsider:
    slack-other: { act: [slack.post] }
`

// secretPath is the webhook URL's secret part, which must never leave the adapter.
const secretPath = "services/T0/B0/s3cretpath"

// subject is a run's subject: it is on no connection here, as a slack.post
// grant needs none.
var subject = core.SubjectKey{Origin: "elsewhere", Kind: "thing", ID: "1"}

// toHooks sends every webhook post to the test's server, whatever its URL
// says, so a real hooks.slack.com webhook URL reaches it.
type toHooks struct{ h *slackHarness }

func (t toHooks) RoundTrip(r *http.Request) (*http.Response, error) {
	u, _ := url.Parse(t.h.hooks.URL)
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
	return http.DefaultTransport.RoundTrip(r)
}

type slackHarness struct {
	*harness.Harness
	hooks *httptest.Server
	mu    sync.Mutex
	got   []string // each webhook request: path and body
	// answer is the webhook's status and body; 0 means 200.
	status int
	body   string
}

func newHarness(t *testing.T) *slackHarness {
	t.Helper()
	h := &slackHarness{}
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
	// Each connection runs as its pod would, posting to the test's webhooks.
	h.Harness = harness.New(t, harness.Options{
		Infos: []adapter.Info{slack.Info}, ConfigYAML: testConfig,
		Open: func(_ context.Context, _ string, c adapter.Connection) (any, error) {
			c.Secrets = map[string][]byte{
				"digest": []byte(slack.WebhookPrefix + secretPath),
				"team":   []byte(slack.WebhookPrefix + "services/T0/B1/other"),
			}
			return slack.Open(c, &http.Client{Transport: toHooks{h}})
		},
	})
	if err := h.Config().CheckAgent("daily-digest", "", "", ""); err != nil {
		t.Fatalf("a slack.post grant off the subject's connection: %v", err)
	}
	return h
}

func (h *slackHarness) newRun(agent string) (string, *core.Run) {
	r := &core.Run{Agent: agent, Subject: subject, Version: "v1"}
	return h.NewRun(r), r
}

func (h *slackHarness) post(token, body string) (int, string) {
	w := h.Do(token, "POST", "/slack-digest/post", strings.NewReader(body))
	return w.Code, w.Body.String()
}

func (h *slackHarness) audit(run *core.Run) []*core.AuditEntry {
	h.T.Helper()
	es, err := h.Store().RunAudit(context.Background(), run.ID)
	if err != nil {
		h.T.Fatal(err)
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
	if len(h.got) != 1 || h.got[0] != "/"+secretPath+` {"blocks":[{"type":"section"}],"text":"Daily digest"}` {
		t.Errorf("webhook got %q", h.got)
	}
	if es := h.audit(run); len(es) != 1 || es[0].Action != slack.ActionPost || es[0].Outcome != core.AuditOK || es[0].Summary != "post to webhook digest" {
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
	outsider, _ := h.newRun("outsider")
	if code, resp := h.post(outsider, `{"text": "hi"}`); code != 403 || !strings.Contains(resp, "no grant on slack-digest") {
		t.Errorf("ungranted post: %d %s", code, resp)
	}
	if len(h.got) != 1 {
		t.Errorf("refused posts reached the webhook: %q", h.got)
	}
}

func TestWebhookURLNeverLeaks(t *testing.T) {
	h := newHarness(t)
	// Slack's answer names the URL; so does net/http's error once it is gone.
	h.status, h.body = 404, "no_service at "+slack.WebhookPrefix+secretPath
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
