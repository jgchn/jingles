package github

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/jgchn/jingles/engine/internal/core"
)

func listed(n int, updated int, head string) map[string]any {
	return map[string]any{"number": n, "updated_at": at(updated), "head": map[string]any{"sha": head}}
}

func numbers(keys []core.SubjectKey) []int {
	var out []int
	for _, k := range keys {
		out = append(out, k.Number)
	}
	return out
}

func TestListPRsReportsChanges(t *testing.T) {
	pulls := []any{listed(1, 2, "a1"), listed(2, 1, "b1")}
	version := 1
	f := newFake(t, map[string]any{
		"/repos/" + repo + "/pulls": etagged(func() string { return fmt.Sprintf(`"v%d"`, version) }, func() any { return pulls }),
	})
	c := newClient(t, f)
	list := func() *Listing {
		t.Helper()
		l, err := c.ListPRs(context.Background(), repo)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	first := list()
	if !slices.Equal(numbers(first.Open), []int{1, 2}) || !slices.Equal(numbers(first.Changed), []int{1, 2}) || first.NotModified {
		t.Errorf("first listing = %+v", first)
	}
	reqs := f.requests()
	if r := reqs[0]; r.URI != "/repos/"+repo+"/pulls?state=open&sort=updated&direction=desc&per_page=100" || r.Header.Get("Authorization") != "Bearer rtok" {
		t.Errorf("listing request = %s %v", r.URI, r.Header)
	}

	second := list()
	if !second.NotModified || len(second.Changed) != 0 || !slices.Equal(numbers(second.Open), []int{1, 2}) {
		t.Errorf("unchanged listing = %+v", second)
	}
	if reqs := f.requests(); reqs[1].Header.Get("If-None-Match") != `"v1"` {
		t.Errorf("second listing sent If-None-Match %q", reqs[1].Header.Get("If-None-Match"))
	}

	// #2 got a push, #1 closed, #3 opened.
	version, pulls = 2, []any{listed(2, 3, "b2"), listed(3, 3, "c1")}
	third := list()
	if third.NotModified || !slices.Equal(numbers(third.Changed), []int{2, 3, 1}) {
		t.Errorf("third listing = %+v", third)
	}

	// A snapshot that failed is reported again, open or gone.
	c.Recheck(core.KindPR, core.SubjectKey{Repo: repo, Number: 3})
	c.Recheck(core.KindPR, core.SubjectKey{Repo: repo, Number: 1})
	if again := list(); !slices.Equal(numbers(again.Changed), []int{3, 1}) || !again.NotModified {
		t.Errorf("rechecked listing = %+v", again)
	}
	if after := list(); len(after.Changed) != 0 {
		t.Errorf("listing after a recheck = %+v", after)
	}
}

func TestListPagesAreConditionalEach(t *testing.T) {
	f := newFake(t, nil)
	page2 := "/repos/" + repo + "/pulls?page=2"
	f.set("/repos/"+repo+"/pulls?state=open&sort=updated&direction=desc&per_page=100",
		etagged(func() string { return `"p1"` }, func() any { return []any{listed(1, 2, "a")} }, "Link", "<"+f.srv.URL+page2+`>; rel="next"`))
	f.set(page2, etagged(func() string { return `"p2"` }, func() any { return []any{listed(2, 1, "b"), listed(1, 2, "a")} }))
	c := newClient(t, f)
	first, err := c.ListPRs(context.Background(), repo)
	if err != nil || !slices.Equal(numbers(first.Open), []int{1, 2}) {
		t.Fatalf("ListPRs = %+v, %v", first, err)
	}
	second, err := c.ListPRs(context.Background(), repo)
	if err != nil || !second.NotModified || !slices.Equal(numbers(second.Open), []int{1, 2}) {
		t.Errorf("second ListPRs = %+v, %v", second, err)
	}
	if f.count("/repos/"+repo+"/pulls") != 4 {
		t.Errorf("page requests = %d, want 4", f.count("/repos/"+repo+"/pulls"))
	}
}

func TestListIssuesSkipsPRs(t *testing.T) {
	f := newFake(t, map[string]any{"/repos/" + repo + "/issues": []any{
		map[string]any{"number": 5, "updated_at": at(1)},
		map[string]any{"number": 6, "updated_at": at(1), "pull_request": map[string]any{"url": "u"}},
	}})
	c := newClient(t, f)
	l, err := c.ListIssues(context.Background(), repo)
	if err != nil || !slices.Equal(numbers(l.Open), []int{5}) || !slices.Equal(numbers(l.Changed), []int{5}) {
		t.Errorf("ListIssues = %+v, %v", l, err)
	}
	// Issues and PRs keep separate listings of the same repo.
	f.set("/repos/"+repo+"/pulls", []any{listed(6, 1, "x")})
	if l, err := c.ListPRs(context.Background(), repo); err != nil || !slices.Equal(numbers(l.Changed), []int{6}) {
		t.Errorf("ListPRs = %+v, %v", l, err)
	}
	if _, err := c.ListIssues(context.Background(), "not-a-repo"); err == nil {
		t.Error("a bad repo was listed")
	}
}

func TestListFailureKeepsTheLastListing(t *testing.T) {
	f := newFake(t, map[string]any{"/repos/" + repo + "/pulls": []any{listed(1, 1, "a")}})
	c := newClient(t, f)
	if _, err := c.ListPRs(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	f.set("/repos/"+repo+"/pulls", status(404))
	if _, err := c.ListPRs(context.Background(), repo); !IsNotFound(err) {
		t.Fatalf("err = %v", err)
	}
	f.set("/repos/"+repo+"/pulls", []any{listed(1, 2, "a")})
	if l, err := c.ListPRs(context.Background(), repo); err != nil || !slices.Equal(numbers(l.Changed), []int{1}) {
		t.Errorf("ListPRs = %+v, %v", l, err)
	}
}
