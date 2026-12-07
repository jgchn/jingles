// Package enginetest runs the jingles adapter behind the controller's api-proxy
// (engine/harness), reading a real store through its Host.
package enginetest

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/jingles/jingles"
	"github.com/jgchn/jingles/engine/harness"
)

// The digest's grant on jingles needs no target off its subject's connection.
const cfgYAML = `
owner: jgchn
connections:
  jingles: { adapter: jingles }
llm: { base_url: "http://litellm" }
images: { agent: a, sandbox: s }
agents:
  daily-digest:
    jingles: { read: [jingles.runs.read] }
`

var t0 = time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)

func TestRunsThroughProxy(t *testing.T) {
	ctx := context.Background()
	h := harness.New(t, harness.Options{Infos: []adapter.Info{jingles.Info}, ConfigYAML: cfgYAML, Now: t0})
	if err := h.Config().CheckAgent("daily-digest", "", "", ""); err != nil {
		t.Errorf("CheckAgent: %v", err)
	}
	st := h.Store()

	// Runs on a subject of a connection this test has none of: the adapter
	// reads them from the store all the same.
	change := core.SubjectKey{Origin: "elsewhere", Kind: "change", ID: "o/r#7"}
	for i, at := range []time.Time{t0.Add(-48 * time.Hour), t0.Add(-2 * time.Hour), t0.Add(-time.Hour)} {
		r := &core.Run{Agent: "pr-reviewer", Subject: change, Trigger: "new_code", Status: core.RunSucceeded,
			EndState: "READY", AgentsConfigMap: "jingles-agents-secretish", TokenHash: fmt.Sprintf("hash%d", i),
			CostUSD: 0.5, CreatedAt: at, StartedAt: at, EndedAt: at.Add(90 * time.Second)}
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		e := &core.AuditEntry{RunID: r.ID, At: at, Agent: r.Agent, Subject: change, Action: "change.review",
			Body: "the review body", Outcome: core.AuditOK}
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	token := func(agent string) string {
		return h.NewRun(&core.Run{Agent: agent, Subject: core.SubjectKey{Origin: "clock", Kind: "slot", ID: agent + "@2026-12-05T08:00"},
			CreatedAt: t0.Add(-48 * time.Hour)})
	}
	digest, reviewer := token("daily-digest"), token("pr-reviewer")
	get := func(tok, path string) (int, string) {
		w := h.Do(tok, "GET", path, nil)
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
