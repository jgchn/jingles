package jingles_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/conformance"
	"github.com/jgchn/jingles/adapterkit/core"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	_ "github.com/jgchn/jingles/engine/internal/adapter/all"
	"github.com/jgchn/jingles/engine/internal/adapter/jingles"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/host"
	"github.com/jgchn/jingles/engine/internal/proxy"
	"github.com/jgchn/jingles/engine/internal/store"
)

// The digest's grant on jingles needs no connection, and no target off its
// (schedule) subject's connection.
const cfgYAML = `
owner: jgchn
connections:
  github:
    adapter: github
    repos: [o/r]
    actions:
      pr.read: { rest: [{ method: GET, path: "/repos/{repo}/pulls/{number}" }] }
llm: { base_url: "http://litellm" }
images: { agent: a, sandbox: s }
agents:
  daily-digest:
    jingles: { read: [jingles.runs.read] }
  pr-reviewer:
    github: { read: [pr.read] }
`

var t0 = time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)

func TestRunsThroughProxy(t *testing.T) {
	ctx := context.Background()
	raw, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := core.NewFakeClock(t0)
	hosts := host.New(host.Deps{Store: st})
	ads := localtest.New(t, func() *config.Config { return raw }, &engadapter.Local{
		Host: func(conn string) adapter.Host { return hosts.For(conn) },
	}, nil)
	if err := ads.Config().CheckAgent("daily-digest", "", "schedule", "slot"); err != nil {
		t.Errorf("CheckAgent: %v", err)
	}
	px := proxy.New(proxy.Deps{
		Store: st, Config: ads.Config, Clock: clock,
		API: func(ctx context.Context, conn string) (adapter.API, error) {
			h, err := ads.Conns.Handle(ctx, conn)
			if err != nil {
				return nil, err
			}
			api, _ := adapter.As[adapter.API](h)
			return api, nil
		},
	})

	pr := core.SubjectKey{Origin: "github", Kind: core.KindPR, ID: "o/r#7"}
	for i, at := range []time.Time{t0.Add(-48 * time.Hour), t0.Add(-2 * time.Hour), t0.Add(-time.Hour)} {
		r := &core.Run{Agent: "pr-reviewer", Subject: pr, Trigger: "new_code", Status: core.RunSucceeded,
			EndState: "READY", AgentsConfigMap: "jingles-agents-secretish", TokenHash: fmt.Sprintf("hash%d", i),
			CostUSD: 0.5, CreatedAt: at, StartedAt: at, EndedAt: at.Add(90 * time.Second)}
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		e := &core.AuditEntry{RunID: r.ID, At: at, Agent: r.Agent, Subject: pr, Action: "pr.review",
			Body: "the review body", Outcome: core.AuditOK}
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	token := func(agent string) string {
		tok := "tok-" + agent
		r := &core.Run{Agent: agent, Subject: core.SubjectKey{Origin: "schedule", Kind: "slot", ID: agent + "@2026-12-05T08:00"},
			Status: core.RunRunning, TokenHash: proxy.HashToken(tok), CreatedAt: t0.Add(-48 * time.Hour)}
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		return tok
	}
	digest, reviewer := token("daily-digest"), token("pr-reviewer")
	get := func(tok, path string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set(core.RunTokenHeader, "Bearer "+tok)
		w := httptest.NewRecorder()
		px.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}

	// The adapter's clock is the system's, so every window names its until.
	since := t0.Add(-24*time.Hour).Format(time.RFC3339) + "&until=" + t0.Format(time.RFC3339)
	code, body := get(digest, "/jingles/runs?since="+since+"&limit=1")
	var got struct {
		Runs []jingles.Run
		Next string
	}
	if err := json.Unmarshal([]byte(body), &got); code != 200 || err != nil {
		t.Fatalf("runs: %d %s", code, body)
	}
	if len(got.Runs) != 1 || got.Next == "" || got.Runs[0].EndState != "READY" || got.Runs[0].Seconds != 90 || got.Runs[0].CostUSD != 0.5 {
		t.Errorf("first page: %s", body)
	}
	code, body2 := get(digest, "/jingles/runs?since="+since+"&after="+got.Next)
	if code != 200 || strings.Count(body2, `"agent"`) != 1 || !strings.Contains(body2, `"next":""`) {
		t.Errorf("second page: %d %s", code, body2)
	}
	for _, bad := range []string{"hash", "secretish", "review body", "token"} {
		if strings.Contains(body+body2, bad) {
			t.Errorf("runs carry %q: %s", bad, body+body2)
		}
	}

	for name, c := range map[string]struct{ tok, path, want string }{
		"no grant on jingles": {reviewer, "/jingles/runs?since=" + since, "no grant on jingles"},
		"audit not granted":   {digest, "/jingles/audit?since=" + since, "no grant for jingles.audit.read"},
		"window too long":     {digest, "/jingles/runs?since=" + t0.Add(-32*24*time.Hour).Format(time.RFC3339) + "&until=" + t0.Format(time.RFC3339), "at most 31 days"},
	} {
		if code, body := get(c.tok, c.path); code/100 != 4 || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}

// Opened with only its name and a Host, as in its own pod, the API reads the
// store through the host API.
func TestOverRPC(t *testing.T) {
	ctx := context.Background()
	h := adaptertest.NewHost()
	pr := adaptertest.Key(adaptertest.KindItem, "7")
	h.AddRun(&core.Run{ID: 1, Agent: "pr-reviewer", Subject: pr, Status: core.RunSucceeded, EndState: "READY", CreatedAt: t0.Add(-time.Hour)})
	h.AddSubject(&adaptertest.Subject{Kind: adaptertest.KindItem, ID: "7"})
	info, _ := adapter.Lookup(jingles.Name)
	api := conformance.Start(t, *info, adapter.Connection{Name: jingles.Name}, h).Handle.(adapter.API)
	call := adapter.Call{Run: &core.Run{ID: 2, Agent: "daily-digest"}, Method: http.MethodGet, Path: "/runs",
		RawQuery: "since=" + t0.Add(-24*time.Hour).Format(time.RFC3339) + "&until=" + t0.Format(time.RFC3339),
		Log:      &adaptertest.Ledger{Host: h, E: core.AuditEntry{RunID: 2, Agent: "daily-digest"}}}
	resp, err := api.Handle(ctx, call, adapter.Grant{Agent: "daily-digest", Read: []adapter.Act{{Action: jingles.ActionRuns}}})
	var got struct{ Runs []jingles.Run }
	if err != nil || resp.Status != http.StatusOK || json.Unmarshal(resp.Body, &got) != nil ||
		len(got.Runs) != 1 || got.Runs[0].EndState != "READY" || got.Runs[0].Label != "7" {
		t.Errorf("runs: %v %d %s", err, resp.Status, resp.Body)
	}
}
