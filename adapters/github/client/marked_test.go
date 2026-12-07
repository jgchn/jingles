package ghclient

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/markers"
)

func TestFindMarked(t *testing.T) {
	m := markers.Marker{Agent: "pr-reviewer", Run: 7, Call: 2, SHA: headSHA}
	other := markers.Marker{Agent: "pr-reviewer", Run: 7, Call: 3, SHA: headSHA}
	body := func(text string, mk markers.Marker) string { return text + "\n\n" + mk.String() }
	for _, tc := range []struct {
		name              string
		kind              core.SubjectKind
		reviews, comments []any
		inline            []any
		wantKind          string
		wantID            int64
	}{
		{"none", ghcore.KindPR, nil, nil, nil, "", 0},
		{"a review", ghcore.KindPR, []any{map[string]any{"id": 9, "user": usr(owner), "body": body("ok", m), "state": "APPROVED", "commit_id": headSHA, "submitted_at": at(1), "html_url": "u9"}}, nil, nil, PostedReview, 9},
		{"another call's review", ghcore.KindPR, []any{map[string]any{"id": 9, "user": usr(owner), "body": body("ok", other), "submitted_at": at(1)}}, nil, nil, "", 0},
		{"not mine", ghcore.KindPR, []any{map[string]any{"id": 9, "user": usr("mallory"), "body": body("ok", m), "submitted_at": at(1)}}, nil, nil, "", 0},
		{"not the last line", ghcore.KindPR, []any{map[string]any{"id": 9, "user": usr(owner), "body": m.String() + "\nmore text after it", "submitted_at": at(1)}}, nil, nil, "", 0},
		{"a trailing newline", ghcore.KindPR, nil, []any{map[string]any{"id": 4, "user": usr(owner), "body": body("hi", m) + "\n", "created_at": at(1)}}, nil, PostedIssueComment, 4},
		{"a thread reply", ghcore.KindPR, nil, nil, []any{map[string]any{"id": 5, "user": usr(owner), "body": body("fixed", m), "created_at": at(1), "pull_request_review_id": 3}}, PostedReviewComment, 5},
		{
			"the review before its inline comments", ghcore.KindPR,
			[]any{map[string]any{"id": 9, "user": usr(owner), "body": body("ok", m), "submitted_at": at(1)}}, nil,
			[]any{map[string]any{"id": 5, "user": usr(owner), "body": body("nit", m), "created_at": at(1), "pull_request_review_id": 9}},
			PostedReview, 9,
		},
		{"an issue comment", ghcore.KindIssue, nil, []any{map[string]any{"id": 4, "user": usr(owner), "body": body("hi", m), "created_at": at(1)}}, nil, PostedIssueComment, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			num := "/7"
			if tc.kind == ghcore.KindIssue {
				num = "/8"
			}
			routes := map[string]any{base + "/issues" + num + "/comments": orEmpty(tc.comments)}
			if tc.kind == ghcore.KindPR {
				routes[base+"/pulls"+num+"/reviews"] = orEmpty(tc.reviews)
				routes[base+"/pulls"+num+"/comments"] = orEmpty(tc.inline)
			}
			c := newClient(t, newFake(t, routes))
			key := prKey
			if tc.kind == ghcore.KindIssue {
				key.Number = 8
			}
			got, err := c.FindMarked(context.Background(), tc.kind, key, m)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantKind == "" {
				if got != nil {
					t.Errorf("found %+v", got)
				}
				return
			}
			if got == nil || got.Kind != tc.wantKind || got.ID != tc.wantID || got.Marker != m {
				t.Errorf("found %+v", got)
			}
		})
	}
}

func orEmpty(v []any) []any {
	if v == nil {
		return []any{}
	}
	return v
}

func TestMarkedReviews(t *testing.T) {
	older := "<!-- pr-reviewer sha=" + headSHA + " draft=3 -->" // the Python controller's form
	routes := map[string]any{base + "/pulls/7/reviews": []any{
		map[string]any{"id": 1, "node_id": "R1", "user": usr(owner), "body": "x\n" + older, "state": "COMMENTED", "commit_id": headSHA, "submitted_at": at(1), "html_url": "u1"},
		map[string]any{"id": 2, "user": usr(owner), "body": "by hand", "state": "APPROVED", "commit_id": headSHA, "submitted_at": at(2)},
		map[string]any{"id": 3, "user": usr(owner), "body": "x\n" + marker(5), "state": "APPROVED", "commit_id": headSHA, "submitted_at": at(3)},
		map[string]any{"id": 4, "user": usr(owner), "body": "x\n" + marker(6), "state": "PENDING", "commit_id": headSHA, "submitted_at": nil},
	}}
	c := newClient(t, newFake(t, routes))
	got, err := c.MarkedReviews(context.Background(), prKey)
	if err != nil || len(got) != 3 {
		t.Fatalf("MarkedReviews = %+v, %v", got, err)
	}
	if r := got[0]; r.ID != 1 || r.NodeID != "R1" || r.URL != "u1" || r.Marker.Draft != 3 || r.Marker.SHA != headSHA || r.State != "COMMENTED" || !r.At.Equal(hours(1)) {
		t.Errorf("first = %+v", r)
	}
	if r := got[1]; r.ID != 3 || r.State != "APPROVED" || r.CommitID != headSHA || r.Marker.Run != 5 {
		t.Errorf("approval = %+v", r)
	}
	if r := got[2]; r.ID != 4 || r.State != "PENDING" || !r.At.IsZero() {
		t.Errorf("pending = %+v", r)
	}
}

func thread(id string, resolved bool, commentID int64, author, body, reviewBody string) map[string]any {
	return map[string]any{"id": id, "isResolved": resolved, "path": "a.go", "comments": map[string]any{"nodes": []any{
		map[string]any{"databaseId": commentID, "author": map[string]any{"login": author}, "body": body, "pullRequestReview": map[string]any{"body": reviewBody}},
	}}}
}

func TestMarkedThreads(t *testing.T) {
	pages := []map[string]any{
		{"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"}, "nodes": []any{
			thread("T1", false, 1, owner, "fix this", "Summary\n"+marker(2)), // marked through its review
			thread("T2", true, 2, "bob", "why?", ""),
		}},
		{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}, "nodes": []any{
			thread("T3", true, 3, owner, "done\n"+marker(4), ""), // marked itself
			thread("T4", false, 4, owner, "by hand", "by hand"),
			thread("T5", false, 5, "mallory", "x\n"+marker(4), ""), // not mine
			map[string]any{"id": "T6", "isResolved": false, "comments": map[string]any{"nodes": []any{}}},
		}},
	}
	var vars []map[string]any
	f := newFake(t, map[string]any{"/graphql": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		vars = append(vars, req.Variables)
		page := pages[min(len(vars)-1, 1)]
		jsonBody(map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviewThreads": page}}}})(w, r)
	})})
	c := newClient(t, f)
	got, err := c.MarkedThreads(context.Background(), prKey)
	if err != nil || len(got) != 2 {
		t.Fatalf("MarkedThreads = %+v, %v", got, err)
	}
	if got[0].ID != "T1" || got[0].IsResolved || got[0].CommentID != 1 || got[0].Path != "a.go" || got[0].Marker.Run != 2 {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].ID != "T3" || !got[1].IsResolved || got[1].Marker.Run != 4 {
		t.Errorf("second = %+v", got[1])
	}
	if len(vars) != 2 || vars[0]["owner"] != "inference-sim" || vars[0]["name"] != "inference-sim" || vars[0]["number"] != float64(7) || vars[0]["cursor"] != nil || vars[1]["cursor"] != "c1" {
		t.Errorf("variables = %v", vars)
	}
}

func TestHeldRuns(t *testing.T) {
	routes := map[string]any{base + "/actions/runs": map[string]any{"workflow_runs": []any{
		heldCI,
		workflowRunJSON(29, 2, 299, map[string]any{"conclusion": "action_required"}), // superseded by 30
		workflowRunJSON(40, 4, 400, nil),
	}}}
	c := newClient(t, newFake(t, routes))
	got, err := c.HeldRuns(context.Background(), repo, headSHA)
	if err != nil || len(got) != 1 || got[0] != (HeldRun{ID: 30, Name: "CI", Path: ".github/workflows/ci.yml"}) {
		t.Errorf("HeldRuns = %+v, %v", got, err)
	}

	// Unlike a snapshot, the helper does not read missing access as nothing held.
	c = newClient(t, newFake(t, map[string]any{base + "/actions/runs": status(403)}))
	if _, err := c.HeldRuns(context.Background(), repo, headSHA); !IsForbidden(err) {
		t.Errorf("err = %v", err)
	}
}
