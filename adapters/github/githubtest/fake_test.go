package githubtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// A seed opens its PRs on branches it makes in the bare repo, and its issues.
func TestApply(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	remotes := t.TempDir()
	bare := InitRepo(remotes, "o/r")
	f := New(Options{Repo: "o/r", Owner: "me", Remotes: remotes})
	got, err := f.Apply(Seed{
		PRs: []SeedPR{{Author: "alice", Title: "Fix", Branch: "fix", Requested: []string{"me"},
			Reviews: []SeedReview{{State: "APPROVED", Commit: "0123", Body: "Old."}, {State: "COMMENTED", Body: "Now."}}}},
		Issues: []SeedIssue{{Author: "bob", Title: "Crash", Assignees: []string{"me"}}},
	})
	if err != nil || !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("Apply = %v, %v", got, err)
	}
	if head := f.Head(1); head != Git(bare, "rev-parse", "refs/heads/fix") || head != Git(bare, "rev-parse", "refs/pull/1/head") {
		t.Errorf("PR 1's head %s is not its branch", head)
	}
	if s := f.Subject(1); !slices.Equal(s.Requested, []string{"me"}) {
		t.Errorf("PR 1 = %+v", s)
	}
	if rv := f.Reviews(1); len(rv) != 2 || rv[0]["commit_id"] != "0123" || rv[1]["commit_id"] != f.Head(1) || rv[1]["state"] != "COMMENTED" {
		t.Errorf("PR 1's reviews = %v", rv)
	}
	if s := f.Subject(2); s.PR || !slices.Equal(s.Assignees, []string{"me"}) {
		t.Errorf("issue 2 = %+v", s)
	}

	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + "/repos/o/r/issues?state=open")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var listed []map[string]any
	if json.NewDecoder(resp.Body).Decode(&listed); len(listed) != 2 {
		t.Errorf("listed %v", listed)
	}
	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "-q", srv.URL+GitPath+"/o/r.git", clone).CombinedOutput(); err != nil {
		t.Fatalf("clone over HTTP: %v\n%s", err, out)
	}
	if got := Git(clone, "rev-parse", "origin/fix"); got != f.Head(1) {
		t.Errorf("the clone's fix is %s", got)
	}
}
