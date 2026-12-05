package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// The subject key migration on a database as the engine left it before: the one
// migration where a mistake loses production state.
func TestSubjectKeyMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jingles.db")
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:10] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	closedAt := time.Date(2026, 11, 2, 10, 30, 0, 0, time.UTC)
	open := `{"kind":"pr","pr":{"Repo":"o/r","Number":1,"HeadSHA":"abc","State":"open","Author":"jgchn","ClosedAt":"0001-01-01T00:00:00Z"}}`
	closed := `{"kind":"issue","issue":{"Repo":"o/r","Number":2,"State":"closed","ClosedAt":"2026-11-02T10:30:00Z"}}`
	seed := []string{
		`INSERT INTO runs (id, agent, kind, repo, number, trigger, head_sha, status, created_at, end_applied)
			VALUES (1, 'pr-fixer', 'pr', 'o/r', 1, 'new_code', 'abc', 'succeeded', 1, 1),
			       (7, 'issue-reviewer', 'issue', 'o/r', 2, 'first_sight', '', 'running', 2, 0)`,
		`INSERT INTO subjects (repo, number, kind, snapshot, updated_at, closed_at) VALUES
			('o/r', 1, 'pr', '` + open + `', 5, 0),
			('o/r', 2, 'issue', '` + closed + `', 6, 0),
			('o/r', 3, 'issue', '', 7, 99)`,
		`INSERT INTO agent_subjects (agent, repo, number, snapshot, first_seen, rounds, hold_since, hold_head, hold_trigger, last_head, updated_at) VALUES
			('pr-reviewer', 'o/r', 1, '` + open + `', 1, 2, 3, 'abc', 'new_code', 'old', 4),
			('issue-reviewer', 'o/r', 9, '{"kind":"issue","issue":{"Repo":"o/r","Number":9,"State":"open"}}', 1, 0, 0, '', '', '', 4),
			('pr-reviewer', 'o/r', 10, '', 1, 0, 0, '', '', '', 4)`,
		`INSERT INTO audit (run_id, seq, at, agent, repo, number, path, outcome, response_id) VALUES
			(1, 1, 1, 'pr-fixer', 'o/r', 1, '/builtin/push', 'ok', 'def'),
			(1, 2, 2, 'pr-fixer', 'o/r', 1, '/github/repos/o/r/issues/1/comments', 'ok', '55'),
			(7, 1, 3, 'issue-reviewer', 'o/r', 2, '/github/repos/o/r/issues/2/comments', 'unknown', '')`,
		`INSERT INTO review_drafts (id, run_id, agent, repo, number, commit_id, mode, status, created_at, updated_at)
			VALUES (4, 1, 'pr-fixer', 'o/r', 1, 'abc', 'manual', 'pending', 1, 1)`,
		`INSERT INTO review_feedback (agent, run_id, draft_id, repo, number, finding, signal, created_at)
			VALUES ('pr-fixer', 1, 4, 'o/r', 1, 'nit', 'bad', 1)`,
		`INSERT INTO pings (kind, repo, number, head, sent_at) VALUES ('ready', 'o/r', 1, 'abc', 1)`,
		`INSERT INTO script_state (agent, repo, number, head, value, updated_at) VALUES ('pr-assigner', 'o/r', 1, 'abc', '{"x":1}', 1)`,
		`INSERT INTO agent_marks (agent, repo, number, active_at, acked_at) VALUES ('issue-reviewer', 'o/r', 2, 5, 6)`,
		`INSERT INTO pending_pings (agent, repo, number, kind, head, run_head, end_state, detail, created_at)
			VALUES ('pr-reviewer', 'o/r', 1, 'ready', 'def', 'abc', 'READY', 'ok', 1)`,
		`INSERT INTO agent_repos (agent, repo, watched_since) VALUES ('issue-reviewer', 'o/r', 8)`,
		`PRAGMA user_version = 10`,
	}
	for _, s := range seed {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%v\n%s", err, s)
		}
	}
	db.Close()

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s.Schemas = testSchemas
	defer s.Close()
	pr1 := ghKey(core.KindPR, "o/r#1")
	issue2 := ghKey(core.KindIssue, "o/r#2")

	if r, err := s.GetRun(ctx, 7); err != nil || r.Subject != issue2 || r.Status != core.RunRunning {
		t.Errorf("run 7 = %+v, %v", r, err)
	}
	if r, err := s.GetRun(ctx, 1); err != nil || r.Subject != pr1 || r.Version != "abc" {
		t.Errorf("run 1 = %+v, %v", r, err)
	}
	if missed, err := s.EndsToApply(ctx); err != nil || len(missed) != 0 {
		t.Errorf("end_applied lost: %v, %v", missed, err)
	}
	// New runs continue the ids, so the audit of old ones is never mixed up.
	next := &core.Run{Agent: "pr-fixer", Subject: pr1, Status: core.RunQueued, CreatedAt: t0}
	if err := s.CreateRun(ctx, next); err != nil || next.ID != 8 {
		t.Errorf("next run id = %d, %v", next.ID, err)
	}

	// Its snapshots are in the old form until the adapter migrates them.
	if _, err := s.GetSubject(ctx, pr1); !errors.Is(err, ErrLegacySnapshot) {
		t.Errorf("an old snapshot reads as %v", err)
	}
	if n := migrateLegacy(t, s, "github"); n != 4 {
		t.Errorf("%d old snapshots, want 4", n)
	}
	snap, err := s.GetSubject(ctx, pr1)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := asLocal(t, snap).(*ghRow); !ok || p.Key() != pr1 || p.HeadSHA != "abc" || p.Author != "jgchn" || snap.CEL()["author"] != "jgchn" {
		t.Errorf("PR snapshot = %+v", snap)
	}
	if got, err := s.OpenSnapshots(ctx, "github", core.KindPR); err != nil || len(got) != 1 || got[0].Key() != pr1 {
		t.Errorf("open PRs = %v, %v", got, err)
	}
	closedSubjects, err := s.ClosedSubjects(ctx)
	if err != nil || len(closedSubjects) != 2 {
		t.Fatalf("closed = %+v, %v", closedSubjects, err)
	}
	for _, c := range closedSubjects {
		switch c.Key {
		case issue2:
			if !c.ClosedAt.Equal(closedAt) || c.Dropped {
				t.Errorf("closed issue = %+v", c)
			}
		case ghKey(core.KindIssue, "o/r#3"):
			if !c.ClosedAt.Equal(fromTS(99)) || !c.Dropped {
				t.Errorf("dropped issue = %+v", c)
			}
		default:
			t.Errorf("closed subject %v", c.Key)
		}
	}

	a, err := s.GetAgentSubject(ctx, "pr-reviewer", pr1)
	if err != nil || a.Rounds != 2 || a.HoldVersion != "abc" || a.HoldTrigger != "new_code" || a.LastVersion != "old" || a.Snapshot.Version() != "abc" {
		t.Errorf("agent subject = %+v, %v", a, err)
	}
	// Rows no subject or run names: the snapshot's kind, else pr.
	if a, err := s.GetAgentSubject(ctx, "issue-reviewer", ghKey(core.KindIssue, "o/r#9")); err != nil || a.Snapshot.Key().Kind != core.KindIssue {
		t.Errorf("agent subject without a subject row = %+v, %v", a, err)
	}
	if _, err := s.GetAgentSubject(ctx, "pr-reviewer", ghKey(core.KindPR, "o/r#10")); err != nil {
		t.Errorf("agent subject without a kind: %v", err)
	}

	entries, err := s.RunAudit(ctx, 1)
	if err != nil || len(entries) != 2 || entries[0].Subject != pr1 || entries[0].Version != "def" || entries[1].Version != "" {
		t.Errorf("audit = %+v, %v", entries, err)
	}
	if ok, err := s.Produced(ctx, pr1, "def"); err != nil || !ok {
		t.Errorf("the push's commit is not its own: %v", err)
	}
	if u, err := s.UnsettledAudit(ctx); err != nil || len(u) != 1 || u[0].Subject != issue2 {
		t.Errorf("unsettled = %+v, %v", u, err)
	}
	if d, err := s.GetRecord(ctx, "github", "review_drafts", "4"); err != nil || !strings.Contains(string(d.Value), `"subject":"`+pr1.String()+`"`) {
		t.Errorf("review draft = %s, %v", d.Value, err)
	}
	if f, err := s.FeedbackFor(ctx, "pr-fixer", time.Time{}); err != nil || len(f) != 1 || f[0].Subject != pr1 {
		t.Errorf("feedback = %+v, %v", f, err)
	}
	if first, err := s.RecordPing(ctx, "ready", pr1, "abc", t0); err != nil || first {
		t.Errorf("the ping sent before is forgotten: %v, %v", first, err)
	}
	if v, err := s.GetScriptState(ctx, "pr-assigner", pr1, "abc"); err != nil || string(v) != `{"x":1}` {
		t.Errorf("script state = %s, %v", v, err)
	}
	if m, err := s.GetMarks(ctx, "issue-reviewer", issue2); err != nil || m.ActiveAt != fromTS(5) || m.AckedAt != fromTS(6) {
		t.Errorf("marks = %+v, %v", m, err)
	}
	if p, err := s.PendingPings(ctx); err != nil || len(p) != 1 || p[0].Subject != pr1 || p[0].Version != "def" || p[0].RunVersion != "abc" || p[0].EndState != "READY" {
		t.Errorf("pending pings = %+v, %v", p, err)
	}
	if at, err := s.WatchedSince(ctx, "issue-reviewer", "github/o/r", t0); err != nil || !at.Equal(fromTS(8)) {
		t.Errorf("watched since = %v, %v", at, err)
	}
	var bad int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&bad); err != nil || bad != 0 {
		t.Errorf("foreign key violations: %d, %v", bad, err)
	}
}

// ghRow reads the GitHub snapshots the migration writes (types github.pr and
// github.issue), and a stand-in github adapter has their kinds, without the
// GitHub adapter, which the store's tests do not link.
type ghRow struct {
	kind     core.SubjectKind
	Origin   string
	Repo     string
	Number   int
	HeadSHA  string
	State    string
	Author   string
	ClosedAt time.Time
}

func init() {
	fields := map[string]adapter.Type{"state": adapter.String, "author": adapter.String}
	adapter.Register(adapter.Info{Name: "github", Capabilities: []adapter.Capability{adapter.CapSource},
		Kinds: []adapter.KindSchema{{Kind: core.KindPR, Fields: fields}, {Kind: core.KindIssue, Fields: fields}}})
	for _, kind := range []core.SubjectKind{core.KindPR, core.KindIssue} {
		core.RegisterSnapshot("github."+string(kind), func(b []byte) (core.Snapshot, error) {
			r := &ghRow{kind: kind}
			return r, json.Unmarshal(b, r)
		})
	}
}

// ghKey is the key of a subject on the github connection.
func ghKey(kind core.SubjectKind, id string) core.SubjectKey {
	return core.SubjectKey{Origin: "github", Kind: kind, ID: id}
}

func (r *ghRow) Key() core.SubjectKey {
	return core.SubjectKey{Origin: r.Origin, Kind: r.kind, ID: fmt.Sprintf("%s#%d", r.Repo, r.Number)}
}
func (r *ghRow) Type() string          { return "github." + string(r.kind) }
func (r *ghRow) Version() string       { return r.HeadSHA }
func (r *ghRow) ActivityAt() time.Time { return time.Time{} }
func (r *ghRow) Open() bool            { return r.State == "open" }
func (r *ghRow) ClosedTime() time.Time { return r.ClosedAt }
func (r *ghRow) Label() string         { return r.Key().ID }
func (r *ghRow) URL() string           { return "" }
func (r *ghRow) Scope() string         { return r.Repo }
func (r *ghRow) CEL() map[string]any {
	return map[string]any{"state": r.State, "author": r.Author}
}
