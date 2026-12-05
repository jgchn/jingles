package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

func TestRecords(t *testing.T) {
	s, _ := open(t)
	put := func(conn string, r adapter.Record) (adapter.Record, error) { return s.PutRecord(ctx, conn, r) }
	a, err := put("github", adapter.Record{Collection: "drafts", ID: "1", Value: json.RawMessage(`{"status":"sending","n":3}`)})
	if err != nil || a.Revision != 1 {
		t.Fatalf("create = %+v, %v", a, err)
	}
	if _, err := put("github", adapter.Record{Collection: "drafts", ID: "1", Value: json.RawMessage(`{}`)}); !errors.Is(err, ErrConflict) {
		t.Errorf("a second create: %v", err)
	}
	// Each connection has its own records.
	if _, err := put("github-b", adapter.Record{Collection: "drafts", ID: "1", Value: json.RawMessage(`{"status":"pending"}`)}); err != nil {
		t.Errorf("another connection's create: %v", err)
	}
	a.Value = json.RawMessage(`{"status":"pending","n":3}`)
	if a, err = put("github", a); err != nil || a.Revision != 2 {
		t.Fatalf("update = %+v, %v", a, err)
	}
	stale := a
	stale.Revision = 1
	if _, err := put("github", stale); !errors.Is(err, ErrConflict) {
		t.Errorf("a stale update: %v", err)
	}
	if _, err := put("github", adapter.Record{Collection: "drafts", ID: "2", Value: json.RawMessage(`{`)}); err == nil {
		t.Error("a value that is not JSON was stored")
	}
	if got, err := s.GetRecord(ctx, "github", "drafts", "1"); err != nil || string(got.Value) != string(a.Value) || got.Revision != 2 {
		t.Errorf("get = %+v, %v", got, err)
	}
	if _, err := s.GetRecord(ctx, "github", "drafts", "9"); !errors.Is(err, ErrNotFound) {
		t.Errorf("get a missing record: %v", err)
	}
	if _, err := put("github", adapter.Record{Collection: "drafts", ID: "3", Value: json.RawMessage(`{"status":"sending","n":3.0}`)}); err != nil {
		t.Fatal(err)
	}
	ids := func(rs []adapter.Record, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rs {
			out = append(out, r.ID)
		}
		return out
	}
	if got := ids(s.ListRecords(ctx, "github", "drafts")); len(got) != 2 || got[0] != "1" || got[1] != "3" {
		t.Errorf("list = %v", got)
	}
	if got := ids(s.FindRecords(ctx, "github", "drafts", "status", "pending")); len(got) != 1 || got[0] != "1" {
		t.Errorf("find pending = %v", got)
	}
	if got := ids(s.FindRecords(ctx, "github", "drafts", "n", int64(3))); len(got) != 2 {
		t.Errorf("find n = 3: %v", got)
	}
	if got := ids(s.FindRecords(ctx, "github", "drafts", "n", "3")); len(got) != 0 {
		t.Errorf("a string matched a number: %v", got)
	}
	if _, err := s.FindRecords(ctx, "github", "drafts", "a') OR 1=1 --", 1); err == nil {
		t.Error("a field that is no key was queried")
	}
	if err := s.DeleteRecord(ctx, "github", "drafts", "1", 1); !errors.Is(err, ErrConflict) {
		t.Errorf("a stale delete: %v", err)
	}
	if err := s.DeleteRecord(ctx, "github", "drafts", "1", 2); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRecord(ctx, "github", "drafts", "1", 2); err != nil {
		t.Errorf("deleting a deleted record: %v", err)
	}
	if got := ids(s.ListRecords(ctx, "github-b", "drafts")); len(got) != 1 {
		t.Errorf("the other connection's records = %v", got)
	}
}

func TestFeedbackFor(t *testing.T) {
	s, _ := open(t)
	add := func(conn, id, agent string, at time.Time) {
		t.Helper()
		f := adapter.Feedback{Agent: agent, RunID: 1, Feedback: core.Feedback{Subject: pr, Finding: id, Signal: "bad", At: at}}
		b, _ := json.Marshal(f)
		if _, err := s.PutRecord(ctx, conn, adapter.Record{Collection: adapter.FeedbackCollection, ID: id, Value: b}); err != nil {
			t.Fatal(err)
		}
	}
	add("github", "a", "pr-reviewer", t0)
	add("github-b", "b", "pr-reviewer", t0.Add(2*time.Hour))
	add("github", "c", "pr-reviewer", t0.Add(time.Hour))
	add("github", "d", "pr-fixer", t0.Add(time.Hour))
	if _, err := s.PutRecord(ctx, "github", adapter.Record{Collection: "drafts", ID: "x", Value: json.RawMessage(`{"agent":"pr-reviewer"}`)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.FeedbackFor(ctx, "pr-reviewer", t0.Add(time.Minute))
	if err != nil || len(got) != 2 || got[0].Finding != "b" || got[1].Finding != "c" {
		t.Errorf("feedback = %+v, %v", got, err)
	}
	if all, _ := s.FeedbackFor(ctx, "pr-reviewer", time.Time{}); len(all) != 3 {
		t.Errorf("all feedback = %+v", all)
	}
}

// The records migration on review delivery's tables as the engine left them.
func TestRecordsMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jingles.db")
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:11] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	created := time.Date(2026, 11, 2, 10, 30, 0, 123_000_000, time.UTC)
	ns := created.UnixNano()
	seed := []string{
		`INSERT INTO runs (id, agent, subject, trigger, status, created_at) VALUES
			(1, 'pr-reviewer', 'github/pr/o/r#1', 'new_code', 'succeeded', 1),
			(2, 'pr-reviewer', 'github-b/pr/o/s#2', 'new_code', 'succeeded', 1)`,
		`INSERT INTO review_drafts (id, run_id, agent, subject, commit_id, event, body, comments, mode, status, review_id, marker, error, created_at, updated_at) VALUES
			(4, 1, 'pr-reviewer', 'github/pr/o/r#1', 'abc', '', 'Body.', '[{"path":"a.go","body":"x"}]', 'manual', 'pending', 77, '<!-- m -->', '', ?, ?),
			(5, 1, 'pr-reviewer', 'github/pr/o/r#1', 'abc', 'COMMENT', 'B', '[]', 'auto', 'posted', 78, '', '', ?, ?),
			(9, 2, 'pr-reviewer', 'github-b/pr/o/s#2', 'def', '', '', '[]', 'manual', 'failed', 0, '', 'why', ?, ?)`,
		`INSERT INTO review_feedback (agent, run_id, draft_id, subject, path, line, finding, signal, created_at) VALUES
			('pr-reviewer', 1, 4, 'github/pr/o/r#1', 'a.go', 3, 'nit', 'bad', ?),
			('pr-reviewer', 1, 4, 'github/pr/o/r#1', '', 0, 'typo', 'edited', ?)`,
		`PRAGMA user_version = 11`,
	}
	args := [][]any{nil, {ns, ns, ns, ns, ns, ns}, {ns, ns}, nil}
	for i, stmt := range seed {
		if _, err := db.Exec(stmt, args[i]...); err != nil {
			t.Fatalf("%v\n%s", err, stmt)
		}
	}
	db.Close()

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s.Schemas = testSchemas
	defer s.Close()
	var draft struct {
		ID       int64           `json:"id"`
		RunID    int64           `json:"run_id"`
		Subject  core.SubjectKey `json:"subject"`
		Comments json.RawMessage `json:"comments"`
		Status   string          `json:"status"`
		ReviewID int64           `json:"review_id"`
		Marker   string          `json:"marker"`
		Created  time.Time       `json:"created"`
	}
	r, err := s.GetRecord(ctx, "github", "review_drafts", "4")
	if err != nil || json.Unmarshal(r.Value, &draft) != nil {
		t.Fatalf("draft 4 = %s, %v", r.Value, err)
	}
	if draft.ID != 4 || draft.RunID != 1 || draft.Subject.Origin != "github" || draft.Status != "pending" || draft.ReviewID != 77 ||
		draft.Marker != "<!-- m -->" || string(draft.Comments) != `[{"path":"a.go","body":"x"}]` || !draft.Created.Equal(created) {
		t.Errorf("draft 4 = %+v", draft)
	}
	if got, _ := s.FindRecords(ctx, "github", "review_drafts", "review_id", 78); len(got) != 1 || got[0].ID != "5" {
		t.Errorf("draft by review id = %+v", got)
	}
	if got, _ := s.ListRecords(ctx, "github-b", "review_drafts"); len(got) != 1 || got[0].ID != "9" {
		t.Errorf("github-b's drafts = %+v", got)
	}
	for conn, want := range map[string]string{"github": "5", "github-b": "9"} {
		if c, err := s.GetRecord(ctx, conn, "counters", "review_drafts"); err != nil || string(c.Value) != want {
			t.Errorf("%s's draft counter = %s, %v", conn, c.Value, err)
		}
	}
	fb, err := s.FeedbackFor(ctx, "pr-reviewer", time.Time{})
	if err != nil || len(fb) != 2 || fb[0].Finding != "typo" || fb[1].Path != "a.go" || fb[1].Line != 3 || !fb[1].At.Equal(created) || fb[1].RunID != 1 {
		t.Errorf("feedback = %+v, %v", fb, err)
	}
	if ids, _ := s.ListRecords(ctx, "github", adapter.FeedbackCollection); len(ids) != 2 || ids[0].ID != "4-0" || ids[1].ID != "4-1" {
		t.Errorf("feedback ids = %+v", ids)
	}
	for _, table := range []string{"review_drafts", "review_feedback"} {
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name = ?", table).Scan(&n); err != nil || n != 0 {
			t.Errorf("table %s is still there: %d, %v", table, n, err)
		}
	}
}
