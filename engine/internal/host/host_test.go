package host

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/store"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
)

const cfgYAML = `
owner: jgchn
connections:
  fake: { adapter: fake, scope: [fake/all] }
  fake-b: { adapter: fake, scope: [fake/all] }
llm: { base_url: "http://litellm" }
images: { agent: a, sandbox: s }
agents:
  granted:
    fake: { read: [] }
    fake-b: { read: [] }
`

type fakeJudge struct{ criteria string }

func (j *fakeJudge) Judge(_ context.Context, criteria string, _ []string) (bool, error) {
	j.criteria = criteria
	return true, nil
}

type fakeVerifier struct{ got adapter.VerifyRequest }

func (v *fakeVerifier) Verify(_ context.Context, req adapter.VerifyRequest) (bool, error) {
	v.got = req
	return true, nil
}

type env struct {
	st     *store.Store
	calls  *remote.Calls
	hosts  *Hosts
	judge  *fakeJudge
	verify *fakeVerifier
	alerts []core.Alert
	data   string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	data := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(data, "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Schemas = testSchemas
	t.Cleanup(func() { st.Close() })
	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	set, err := agentfile.Load(map[string]string{
		agentfile.ClaudeMD: "Shared.", agentfile.ClusterPrompt: "Cluster.", "consent.md": "Did they consent?\n",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{st: st, calls: &remote.Calls{}, judge: &fakeJudge{}, verify: &fakeVerifier{}, data: data}
	e.hosts = New(Deps{
		Store: st, Config: func() *config.Config { return cfg }, Judge: e.judge, Verifier: e.verify,
		AgentSets: func(string) (*agentfile.Set, error) { return set, nil },
		Alerts:    func(_ context.Context, a core.Alert) error { e.alerts = append(e.alerts, a); return nil },
		Ledgers:   e.calls.Ledger, DataDir: data,
		Reads: func(conn string) []string {
			if conn == storeReader {
				return []string{adapter.HostReadStore}
			}
			return nil
		},
	})
	return e
}

// storeReader is the connection whose adapter reads the store.
const storeReader = "reader"

func (e *env) run(t *testing.T, agent string, key core.SubjectKey) *core.Run {
	t.Helper()
	r := &core.Run{Agent: agent, Subject: key, Trigger: "new", Status: core.RunRunning, TokenHash: "secret-" + key.String(), CreatedAt: t0}
	if err := e.st.CreateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	return r
}

// A Host answers about its own connection's runs, entries, subjects, and
// records, and nothing else.
func TestHostAnswersOnlyAboutItsConnection(t *testing.T) {
	e := newEnv(t)
	onFake := e.run(t, "watcher", adaptertest.Key(adaptertest.KindItem, "1"))
	granted := e.run(t, "granted", adaptertest.Key(adaptertest.KindItem, "2"))
	other := e.run(t, "watcher", core.SubjectKey{Origin: "elsewhere", Kind: "item", ID: "3"})
	h, hb := e.hosts.For("fake"), e.hosts.For("fake-b")
	if e.hosts.For("fake") != h {
		t.Error("a second Host for one connection")
	}

	if r, err := h.GetRun(ctx, onFake.ID); err != nil || r.TokenHash != "" {
		t.Errorf("own subject's run = %+v, %v", r, err)
	}
	if _, err := hb.GetRun(ctx, onFake.ID); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("another connection's run: %v", err)
	}
	if _, err := hb.GetRun(ctx, granted.ID); err != nil {
		t.Errorf("a run whose agent has a grant here: %v", err)
	}
	if _, err := h.GetRun(ctx, 99); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("a missing run: %v", err)
	}

	// An entry at a path on fake-b makes the other run fake-b's too.
	if _, err := hb.GetRun(ctx, other.ID); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("an unrelated run: %v", err)
	}
	for _, path := range []string{"/fake-b/x", "/fake/y", "/fake-bx/z"} {
		if err := e.st.AppendAudit(ctx, &core.AuditEntry{RunID: other.ID, At: t0, Agent: other.Agent, Subject: other.Subject, Path: path, Outcome: core.AuditOK}); err != nil {
			t.Fatal(err)
		}
	}
	if es, err := hb.RunAudit(ctx, other.ID); err != nil || len(es) != 1 || es[0].Path != "/fake-b/x" {
		t.Errorf("fake-b's entries of the run = %+v, %v", es, err)
	}
	if es, err := h.SubjectAudit(ctx, other.Subject, "", ""); err != nil || len(es) != 1 || es[0].Path != "/fake/y" {
		t.Errorf("fake's entries on the subject = %+v, %v", es, err)
	}

	// AppendAudit takes the run's agent and subject, at a path of its own.
	e1 := &core.AuditEntry{RunID: onFake.ID, Agent: "someone", Path: "/fake/end", Outcome: core.AuditPending}
	if err := h.AppendAudit(ctx, e1); err != nil || e1.Seq != 1 || e1.Agent != "watcher" || e1.Subject != onFake.Subject {
		t.Errorf("append = %+v, %v", e1, err)
	}
	if err := h.AppendAudit(ctx, &core.AuditEntry{RunID: onFake.ID, Path: "/fake-b/end"}); err == nil {
		t.Error("appended at another connection's path")
	}
	e1.Outcome = core.AuditOK
	if err := hb.SettleAudit(ctx, e1); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("settled another connection's entry: %v", err)
	}
	if err := h.SettleAudit(ctx, e1); err != nil {
		t.Errorf("settle: %v", err)
	}

	if err := e.st.PutSubject(ctx, &adaptertest.Subject{Kind: adaptertest.KindItem, ID: "1"}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetSubject(ctx, onFake.Subject); err != nil {
		t.Errorf("own subject: %v", err)
	}
	if _, err := hb.GetSubject(ctx, onFake.Subject); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("another connection's subject: %v", err)
	}
	if _, err := e.hosts.For(storeReader).GetSubject(ctx, onFake.Subject); err != nil {
		t.Errorf("the store reader reads any subject: %v", err)
	}

	if _, err := h.PutRecord(ctx, adapter.Record{Collection: "c", ID: "1", Value: json.RawMessage(`{"a":1}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := hb.GetRecord(ctx, "c", "1"); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("another connection's record: %v", err)
	}
	if _, err := h.PutRecord(ctx, adapter.Record{Collection: "c", ID: "1", Value: json.RawMessage(`{}`)}); !errors.Is(err, adapter.ErrConflict) {
		t.Errorf("a stale put: %v", err)
	}
	if rs, err := h.FindRecords(ctx, "c", "a", 1); err != nil || len(rs) != 1 {
		t.Errorf("find = %+v, %v", rs, err)
	}

	if _, err := h.RunsQueued(ctx, t0.Add(-time.Hour), t0.Add(time.Hour), "", 0, 10); err == nil {
		t.Error("fake read the store")
	}
	runs, err := e.hosts.For(storeReader).RunsQueued(ctx, t0.Add(-time.Hour), t0.Add(time.Hour), "", 0, 10)
	if err != nil || len(runs) != 3 || runs[0].TokenHash != "" {
		t.Errorf("the store reader's runs = %+v, %v", runs, err)
	}
}

func TestJudgeVerifyAndAlert(t *testing.T) {
	e := newEnv(t)
	run := e.run(t, "watcher", adaptertest.Key(adaptertest.KindItem, "1"))
	h := e.hosts.For("fake")
	if yes, err := h.Judge(ctx, run.ID, "consent.md", []string{"yes"}); err != nil || !yes || e.judge.criteria != "Did they consent?\n" {
		t.Errorf("judge = %v, %v, criteria %q", yes, err, e.judge.criteria)
	}
	if _, err := h.Judge(ctx, run.ID, "missing.md", nil); err == nil || !strings.Contains(err.Error(), "not in agents ConfigMap") {
		t.Errorf("missing criteria: %v", err)
	}
	if _, err := e.hosts.For("fake-b").Judge(ctx, run.ID, "consent.md", nil); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("judged another connection's run: %v", err)
	}

	c := e.hosts.Connection(adapter.Connection{Name: "fake"})
	if c.Host != h || c.DataDir != filepath.Join(e.data, "adapters", "fake") || c.RunsDir != filepath.Join(e.data, "runs") {
		t.Errorf("connection = %+v", c)
	}
	src := filepath.Join(c.DataDir, "mirrors", "o", "r.git")
	if ok, err := h.Verify(ctx, adapter.VerifyRequest{Run: &core.Run{ID: run.ID, Agent: "forged"}, Source: src}); err != nil || !ok ||
		e.verify.got.Run.Agent != "watcher" || e.verify.got.Source != src {
		t.Errorf("verify = %v, %v, %+v", ok, err, e.verify.got)
	}
	if _, err := h.Verify(ctx, adapter.VerifyRequest{Run: run, Source: filepath.Join(e.data, "adapters", "fake-b", "x")}); err == nil {
		t.Error("verified over another connection's directory")
	}

	if err := h.Alert(ctx, "github", "down"); err != nil || len(e.alerts) != 1 || e.alerts[0] != (core.Alert{Kind: "github", Text: "down"}) {
		t.Errorf("alert = %+v, %v", e.alerts, err)
	}
	if _, err := h.Ledger("call-1"); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("a Ledger in the controller's process: %v", err)
	}
}
