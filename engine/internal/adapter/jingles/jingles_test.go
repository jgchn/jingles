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
	"github.com/jgchn/jingles/adapterkit/core"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	_ "github.com/jgchn/jingles/engine/internal/adapter/all"
	"github.com/jgchn/jingles/engine/internal/adapter/jingles"
	"github.com/jgchn/jingles/engine/internal/config"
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
	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.CheckAgent("daily-digest", "", "schedule", "slot"); err != nil {
		t.Errorf("CheckAgent: %v", err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := core.NewFakeClock(t0)
	conns := &engadapter.Connections{
		Connection: func(string) (string, adapter.Connection, error) { return "", adapter.Connection{}, fmt.Errorf("none") },
		Hosted:     map[string]any{jingles.Name: jingles.New(st, clock)},
	}
	px := proxy.New(proxy.Deps{
		Store: st, Config: func() *config.Config { return cfg }, Clock: clock,
		API: func(ctx context.Context, conn string) (adapter.API, error) {
			h, err := conns.Handle(ctx, conn)
			if err != nil {
				return nil, err
			}
			return h.(adapter.API), nil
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

	since := t0.Add(-24 * time.Hour).Format(time.RFC3339)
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
		"window too long":     {digest, "/jingles/runs?since=" + t0.Add(-32*24*time.Hour).Format(time.RFC3339), "at most 31 days"},
	} {
		if code, body := get(c.tok, c.path); code/100 != 4 || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}
