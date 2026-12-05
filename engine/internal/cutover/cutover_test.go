package cutover

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
	"github.com/jgchn/jingles/engine/internal/store"
)

const repo = "inference-sim/inference-sim"

var (
	headA = strings.Repeat("a", 40)
	headB = strings.Repeat("b", 40)
	headC = strings.Repeat("c", 40)
	headD = strings.Repeat("d", 40)
	headE = strings.Repeat("e", 40)
	headF = strings.Repeat("f", 40)
	headG = strings.Repeat("1", 40)
	t0    = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
)

func pr(n int) core.SubjectKey { return core.SubjectKey{Repo: repo, Number: n} }

// schema is the CREATE statements of src/jingles/db.py's SCHEMA, verbatim.
func schema(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/python-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The fixture schema is Python's own while the Python controller is in the repo.
func TestSchemaIsPythons(t *testing.T) {
	src, err := os.ReadFile("../../../src/jingles/db.py")
	if os.IsNotExist(err) {
		t.Skip("the Python controller is gone; testdata/python-schema.sql is the last schema it had")
	}
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?ms)^SCHEMA = """\n(.*?)"""`).FindSubmatch(src)
	if m == nil {
		t.Fatal("no SCHEMA in db.py")
	}
	if string(m[1]) != schema(t) {
		t.Error("testdata/python-schema.sql differs from db.py's SCHEMA; copy it again")
	}
}

// pythonDB is a Python database with Python's schema and the rows the import reads.
func pythonDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jingles.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := "2026-12-01T12:00:00+00:00"
	stmts := []string{schema(t), "PRAGMA user_version = 8"}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, s := range stmts {
		exec(s)
	}
	assign := `INSERT INTO assignments (repo, number, head_sha, decision, decided_by, reason,
		evidence_json, decided_at, requested_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	exec(assign, repo, 10, headA, "skip", "rule", "Not mine.", `{"blame": {"me": 0}}`, at, nil)
	exec(assign, repo, 10, headB, "assign", "llm", "I wrote it.", `{"blame": {"me": 9}}`, at, at)
	exec(assign, repo, 11, headC, "error", "llm", "No usable answer.", `{}`, at, nil)
	exec(assign, repo, 12, "abc", "skip", "rule", "bad head", `{}`, at, nil)
	ci := `INSERT INTO ci_approvals (repo, number, head_sha, author, run_ids_json, decision, decided_by,
		reason, concerns_json, evidence_json, decided_at, approved_at, approved_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	exec(ci, repo, 20, headD, "bob", "[7]", "escalate", "llm", "It edits CI.", `["curl in a test"]`, `{}`, at, nil, nil)
	exec(ci, repo, 20, headE, "bob", "[8, 9]", "approve", "llm", "Docs only.", `[]`, `{"inert": true}`, at, nil, nil)
	exec(ci, repo, 20, headE, "bob", "[8, 9]", "approve", "me", "You approved it with /approveci.", `[]`, `{}`, at, at, "me")
	exec(ci, repo, 21, headF, "eve", "[3]", "approve", "rule", "Inert.", `[]`, `{}`, at, at, "auto")
	exec(ci, repo, 22, headC, "carl", "[5]", "approve", "llm", "Plain fix.", `[]`, `{}`, at, nil, nil)
	exec(`INSERT INTO commit_emails (email, login) VALUES ('alice@example.com', 'Alice'), ('nobody@example.com', '')`)
	prRow := `INSERT INTO prs (repo, number, author, title, url, state, gh_state, head_sha,
		last_activity_at, created_at, first_seen_at) VALUES (?, ?, 'bob', 't', 'u', 'WATCHING', ?, ?, ?, ?, ?)`
	exec(prRow, repo, 10, "open", headB, at, at, at)
	exec("UPDATE prs SET round_count = 2 WHERE number = 10")
	exec(prRow, repo, 11, "closed", headC, at, at, at)
	exec("INSERT INTO kv (key, value) VALUES ('paused', '1')")
	return path
}

// keyed is the agent's keyed record.
func keyed(t *testing.T, st *store.Store, agent, key string) map[string]any {
	t.Helper()
	b, _, err := st.GetScriptKey(context.Background(), agent, key)
	if err != nil {
		t.Fatalf("%s %s: %v", agent, key, err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func value(t *testing.T, st *store.Store, agent string, key core.SubjectKey, head string) map[string]any {
	t.Helper()
	b, err := st.GetScriptState(context.Background(), agent, key, head)
	if err != nil {
		t.Fatalf("%s %s %q: %v", agent, key, head, err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// asJSON is v as the scripts read it back.
func asJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	json.Unmarshal(b, &out)
	return out
}

func TestReadPython(t *testing.T) {
	p, err := ReadPython(context.Background(), pythonDB(t), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Notes) != 3 || !strings.Contains(p.Notes[0], `"abc"`) || !strings.Contains(p.Notes[1], "paused") ||
		!strings.Contains(p.Notes[2], "round counts (1 open PRs had rounds) and review drafts Python never posted (0)") {
		t.Errorf("notes = %q, want the bad head, the pause, and what is not carried", p.Notes)
	}
	if !p.Paused {
		t.Error("the pause is not in the plan")
	}
	want := []Seed{
		{Assigner, pr(10), headB}, {Assigner, pr(11), headC},
		{CIApprover, pr(20), headE}, {CIApprover, pr(21), headF}, {CIApprover, pr(22), headC},
	}
	if !reflect.DeepEqual(p.Seeds, want) {
		t.Errorf("seeds = %v, want %v", p.Seeds, want)
	}
	// Two assigner heads of #10, one of #11, and the email cache; four CI approver
	// heads, three head-less indexes, and the approvals of bob and eve.
	if len(p.Records) != 3+1+4+3+2 {
		t.Errorf("%d records, want 13", len(p.Records))
	}
}

func TestReadPythonRefusesOtherDatabases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.db")
	st, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := ReadPython(context.Background(), path, true); err == nil || !strings.Contains(err.Error(), "no assignments table") {
		t.Errorf("err = %v, want no assignments table", err)
	}
}

func TestApply(t *testing.T) {
	ctx := context.Background()
	p, err := ReadPython(ctx, pythonDB(t), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "go.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var log bytes.Buffer
	res, err := Apply(ctx, st, p, t0, &log)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Result{Written: 13, Seeded: 5}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}

	// Keyed and shaped as config/agents/assigner.py writes them.
	got := value(t, st, Assigner, pr(10), headB)
	want := asJSON(t, map[string]any{
		"decision": "assign", "decided_by": "llm", "reason": "I wrote it.", "requested": true,
		"end": "ASSIGN", "evidence": map[string]any{"blame": map[string]any{"me": 9}},
		"decided_at": "2026-12-01T12:00:00+00:00",
	})
	if !reflect.DeepEqual(asJSON(t, got), want) {
		t.Errorf("assigner #10 = %v\nwant %v", got, want)
	}
	if v := value(t, st, Assigner, pr(10), headA); v["end"] != "SKIP" || v["requested"] != false {
		t.Errorf("assigner #10 at A = %v, want a SKIP never requested", v)
	}
	if v := value(t, st, Assigner, pr(11), headC); v["end"] != "ERROR" {
		t.Errorf("assigner #11 = %v, want ERROR", v)
	}
	emails := map[string]any{"alice@example.com": "alice", "nobody@example.com": ""}
	if v := keyed(t, st, Assigner, EmailsKey); !reflect.DeepEqual(v, emails) {
		t.Errorf("assigner email cache = %v, want the lowercased one", v)
	}
	if _, err := st.GetScriptState(ctx, Assigner, pr(10), ""); err == nil {
		t.Error("a PR got a copy of the email cache")
	}

	// Keyed and shaped as config/agents/ci_approver.py writes them.
	if v := value(t, st, CIApprover, pr(20), headD); v["end"] != "NEEDS_LOOK" ||
		v["detail"] != "Needs your look: It edits CI. Concerns: curl in a test." || v["approved_by"] != nil {
		t.Errorf("CI approver #20 at D = %v", v)
	}
	// The newest row wins, and its approval (my /approveci) stays.
	v := value(t, st, CIApprover, pr(20), headE)
	if v["decided_by"] != "me" || v["approved_by"] != "me" || v["end"] != "APPROVED" ||
		!reflect.DeepEqual(v["run_ids"], []any{8.0, 9.0}) || !reflect.DeepEqual(v["concerns"], []any{}) {
		t.Errorf("CI approver #20 at E = %v", v)
	}
	if v := value(t, st, CIApprover, pr(21), headF); v["end"] != "APPROVED" || v["detail"] != "Inert." {
		t.Errorf("CI approver #21 = %v, want APPROVED", v)
	}
	// An approve verdict in auto mode that Python never approved.
	if v := value(t, st, CIApprover, pr(22), headC); v["end"] != "APPROVE_FAILED" || v["approved_by"] != nil {
		t.Errorf("CI approver #22 = %v, want APPROVE_FAILED", v)
	}
	if v := value(t, st, CIApprover, pr(20), ""); !reflect.DeepEqual(v["heads"], []any{headD, headE}) {
		t.Errorf("CI approver #20 heads = %v", v["heads"])
	}
	// Approvals per author, for their later PRs.
	if v := keyed(t, st, CIApprover, ApprovedKeyOf+"bob"); !reflect.DeepEqual(v, asJSON(t, map[string]any{
		"repo": repo, "number": 20, "head": headE, "by": "me"})) {
		t.Errorf("bob's approval = %v", v)
	}
	if v := keyed(t, st, CIApprover, ApprovedKeyOf+"eve"); v["by"] != "auto" {
		t.Errorf("eve's approval = %v", v)
	}

	// Seeds: the engine's first look is still first sight, at the imported head.
	a, err := st.GetAgentSubject(ctx, CIApprover, pr(20))
	if err != nil || a.LastVersion != headE || a.Snapshot != nil || !a.FirstSeen.Equal(t0) {
		t.Errorf("seed = %+v, %v", a, err)
	}
	if m, _ := st.GetMarks(ctx, CIApprover, pr(20)); !m.ActiveAt.Equal(t0) {
		t.Errorf("marks = %+v, want active at the import", m)
	}
	if !strings.Contains(log.String(), "wrote pr-assigner state for "+repo+"#10 at bbbbbbbbbbbb: ASSIGN") {
		t.Errorf("log:\n%s", log.String())
	}

	// Again: nothing changes.
	res, err = Apply(ctx, st, p, t0.Add(time.Hour), &log)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Result{Kept: 13, SeedsKept: 5}); res != want {
		t.Errorf("second run = %+v, want %+v", res, want)
	}
}

// What the Go controller wrote after the cutover is never undone.
func TestApplyKeepsGoState(t *testing.T) {
	ctx := context.Background()
	p, err := ReadPython(ctx, pythonDB(t), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "go.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	put := func(agent string, key core.SubjectKey, head, v string) {
		t.Helper()
		if err := st.PutScriptState(ctx, agent, key, head, json.RawMessage(v), t0); err != nil {
			t.Fatal(err)
		}
	}
	put(CIApprover, pr(20), headD, `{"end": "APPROVED", "approved_by": "other"}`)
	put(CIApprover, pr(20), "", `{"heads": ["`+headG+`", "`+headD+`"]}`)
	if err := st.PutScriptKey(ctx, Assigner, EmailsKey, json.RawMessage(`{"alice@example.com": "alice2"}`), t0); err != nil {
		t.Fatal(err)
	}
	if err := st.PutAgentSubject(ctx, &store.AgentSubject{Agent: Assigner, Subject: pr(10), LastVersion: headG, FirstSeen: t0}); err != nil {
		t.Fatal(err)
	}

	res, err := Apply(ctx, st, p, t0, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Result{Written: 10, Merged: 2, Kept: 1, Seeded: 4, SeedsKept: 1}); res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	if v := value(t, st, CIApprover, pr(20), headD); v["approved_by"] != "other" {
		t.Errorf("the Go record at D was replaced: %v", v)
	}
	if v := value(t, st, CIApprover, pr(20), ""); !reflect.DeepEqual(v["heads"], []any{headE, headG, headD}) {
		t.Errorf("heads = %v, want the imported one first, then the Go ones", v["heads"])
	}
	want := map[string]any{"alice@example.com": "alice2", "nobody@example.com": ""}
	if v := keyed(t, st, Assigner, EmailsKey); !reflect.DeepEqual(v, want) {
		t.Errorf("assigner email cache = %v", v)
	}
	if a, _ := st.GetAgentSubject(ctx, Assigner, pr(10)); a.LastVersion != headG {
		t.Errorf("last_head = %s, want the Go one kept", a.LastVersion)
	}
}

func TestReport(t *testing.T) {
	marker := func(sha string) string { return "Looks good.\n\n<!-- pr-reviewer sha=" + sha + " draft=4 -->" }
	routes := map[string]any{
		"/repos/" + repo + "/pulls": []map[string]any{
			{"number": 2, "head": map[string]any{"sha": headB}},
			{"number": 1, "head": map[string]any{"sha": headA}},
			{"number": 3, "head": map[string]any{"sha": headC}},
		},
		"/repos/" + repo + "/pulls/1/reviews": []map[string]any{
			{"id": 1, "user": map[string]any{"login": "jgchn"}, "body": marker(headA), "state": "COMMENTED"},
		},
		"/repos/" + repo + "/pulls/2/reviews": []map[string]any{
			{"id": 2, "user": map[string]any{"login": "jgchn"}, "body": marker(headA), "state": "COMMENTED"},
			{"id": 3, "user": map[string]any{"login": "mallory"}, "body": marker(headB), "state": "COMMENTED"},
		},
		"/repos/" + repo + "/pulls/3/reviews": []map[string]any{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer read-token" {
			t.Errorf("%s without the read token", r.URL)
		}
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	gh, err := github.New(github.Options{Owner: "jgchn", Tokens: github.Tokens{Read: "read-token"}, BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Report(context.Background(), gh, []string{repo}, &out); err != nil {
		t.Fatal(err)
	}
	want := repo + "#1 at aaaaaaaaaaaa: pr-reviewer reviewed aaaaaaaaaaaa (current head)\n" +
		repo + "#2 at bbbbbbbbbbbb: pr-reviewer reviewed aaaaaaaaaaaa (older head)\n" +
		repo + "#3 at cccccccccccc: no marked review\n" +
		"summary: pr-reviewer reviewed 1 open PRs at their current head and 1 at an older one\n" +
		"summary: 1 open PRs have no marked review\n"
	if out.String() != want {
		t.Errorf("report:\n%s\nwant:\n%s", out.String(), want)
	}
}
