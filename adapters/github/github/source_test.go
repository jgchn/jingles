package github_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	ghclient "github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
)

// A source takes ignore_checks, a config key listing check names, and nothing
// else.
func TestSourceOptions(t *testing.T) {
	if _, err := ghadapter.Options(ghcore.KindPR, time.Minute, map[string]any{"ignore_checks": "review.ignore_checks"}); err != nil {
		t.Errorf("a config key: %v", err)
	}
	for _, tc := range []struct {
		opts map[string]any
		want string
	}{
		{map[string]any{"ignore_checks": []any{"codecov"}}, "config.yaml key"},
		{map[string]any{"ignore_checks": "Review"}, "config.yaml key"},
		// A key the settings do not make a list would ignore nothing.
		{map[string]any{"ignore_checks": "review.approve"}, "does not list check names"},
		{map[string]any{"tz": "UTC"}, "takes no tz"},
	} {
		if _, err := ghadapter.Options(ghcore.KindPR, time.Minute, tc.opts); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want %q", tc.opts, err, tc.want)
		}
	}
}

// View leaves out the checks the ignore_checks key lists in the connection's
// config; a key holding no list ignores nothing.
func TestViewIgnoresChecks(t *testing.T) {
	c := adapter.Connection{Name: "github", Owner: "jgchn", Values: map[string]any{
		"review": map[string]any{"ignore_checks": []any{"codecov/patch"}, "approve": true},
	}}
	src, err := ghadapter.NewSource(nil, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	checks := []ghclient.CheckRun{
		{Name: "test", Status: "completed", Conclusion: "success"},
		{Name: "codecov/patch", Status: "completed", Conclusion: "failure"},
	}
	pr := &ghclient.PR{CI: ghclient.ComputeCI(checks, nil, nil)}
	if pr.CI.State != ghclient.CIFailure {
		t.Fatalf("unviewed CI = %s", pr.CI.State)
	}
	if v := src.View(pr, map[string]any{"ignore_checks": "review.ignore_checks"}).(*ghclient.PR); v.CI.State != ghclient.CISuccess {
		t.Errorf("viewed CI = %s, want success", v.CI.State)
	}
	for _, opts := range []map[string]any{nil, {"ignore_checks": "review.approve"}, {"ignore_checks": "review.nope"}} {
		if v := src.View(pr, opts); v != pr {
			t.Errorf("%v: View changed the snapshot", opts)
		}
	}
}

// A Poll through a fresh client, as after a reopen or restart, snapshots only
// the subjects that moved since the core stored them, open or closed.
func TestPollAfterReopenSnapshotsOnlyChanges(t *testing.T) {
	const repo = "o/r"
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	item := func(n, h int) map[string]any {
		return map[string]any{"number": n, "updated_at": t0.Add(time.Duration(h) * time.Hour), "state": "open", "user": map[string]any{"login": "x"}}
	}
	// Open: #1 as stored, #2 updated since, #3 new. Closed: #4 as stored, #5 new.
	open := []any{item(1, 1), item(2, 2), item(3, 1)}
	closed := []any{item(4, 1), item(5, 1)}
	for _, c := range closed {
		c.(map[string]any)["state"] = "closed"
		c.(map[string]any)["closed_at"] = t0
	}
	var mu sync.Mutex
	var snapped []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any = []any{}
		switch {
		case r.URL.Path == "/repos/"+repo+"/issues" && r.URL.Query().Get("state") == "open":
			body = open
		case r.URL.Path == "/repos/"+repo+"/issues":
			body = closed
		case !strings.HasSuffix(r.URL.Path, "/comments"):
			mu.Lock()
			snapped = append(snapped, r.URL.Path)
			mu.Unlock()
			for _, it := range slices.Concat(open, closed) {
				if strings.HasSuffix(r.URL.Path, "/issues/"+strconv.Itoa(it.(map[string]any)["number"].(int))) {
					body = it
				}
			}
		}
		json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()

	client, err := ghclient.New(ghclient.Options{Owner: "jgchn", BaseURL: srv.URL, Tokens: ghclient.Tokens{Read: "r"}})
	if err != nil {
		t.Fatal(err)
	}
	src, err := ghadapter.NewSource(client, adapter.Connection{Name: ghclient.DefaultOrigin, Owner: "jgchn", Scope: []string{repo}}, core.NewFakeClock(t0))
	if err != nil {
		t.Fatal(err)
	}
	issue := func(n int, state string) *ghclient.Issue {
		is := &ghclient.Issue{Origin: ghclient.DefaultOrigin, Repo: repo, Number: n, State: state, UpdatedAt: t0.Add(time.Hour)}
		if state == "closed" {
			is.ClosedAt = t0
		}
		return is
	}
	byKey := func(snaps ...*ghclient.Issue) map[core.SubjectKey]core.Snapshot {
		m := map[core.SubjectKey]core.Snapshot{}
		for _, s := range snaps {
			m[s.Key()] = s
		}
		return m
	}
	w := adapter.Watch{Kind: ghcore.KindIssue, ClosedWithin: 14 * 24 * time.Hour, Agents: map[string]adapter.Grant{"a": {}},
		Last: byKey(issue(1, "open"), issue(2, "open")), Closed: byKey(issue(4, "closed"))}
	changes, err := src.Poll(context.Background(), w)
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	for _, c := range changes {
		got = append(got, ghclient.RefOf(c.Key).Number)
	}
	want := []string{"/repos/o/r/issues/2", "/repos/o/r/issues/3", "/repos/o/r/issues/5"}
	if !slices.Equal(got, []int{2, 3, 5}) || !slices.Equal(snapped, want) {
		t.Errorf("changes %v, snapshot requests %v; want %v", got, snapped, want)
	}
}

// A Poll that runs out of time returns what it snapshotted, with no error, and
// the next Poll snapshots what it did not get to: whether ctx ends mid-request,
// or a rate-limit wait would outlast its deadline.
func TestPollOutOfTimeGoesOnNextPoll(t *testing.T) {
	const repo = "o/r"
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		// stall answers #2's snapshot on the first Poll, given that Poll's cancel.
		stall func(w http.ResponseWriter, r *http.Request, cancel context.CancelFunc)
	}{
		{"ctx ends", func(_ http.ResponseWriter, r *http.Request, cancel context.CancelFunc) {
			cancel()
			<-r.Context().Done()
		}},
		{"rate limited past the deadline", func(w http.ResponseWriter, _ *http.Request, _ context.CancelFunc) {
			w.Header().Set("Retry-After", "120") // under MaxWait, past the deadline
			w.WriteHeader(http.StatusTooManyRequests)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var open []any
			for n := 1; n <= 3; n++ {
				open = append(open, map[string]any{"number": n, "updated_at": t0, "state": "open", "user": map[string]any{"login": "x"}})
			}
			var mu sync.Mutex
			var snapped []string
			stalled := false
			var cancel context.CancelFunc
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body any = []any{}
				switch {
				case r.URL.Path == "/repos/"+repo+"/issues":
					body = open
				case !strings.HasSuffix(r.URL.Path, "/comments"):
					mu.Lock()
					stall := !stalled && strings.HasSuffix(r.URL.Path, "/issues/2")
					stalled = stalled || stall
					if !stall {
						snapped = append(snapped, r.URL.Path)
					}
					mu.Unlock()
					if stall {
						tc.stall(w, r, cancel)
						return
					}
					n, _ := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
					body = open[n-1]
				}
				json.NewEncoder(w).Encode(body)
			}))
			defer srv.Close()
			client, err := ghclient.New(ghclient.Options{Owner: "jgchn", BaseURL: srv.URL, Tokens: ghclient.Tokens{Read: "r"}})
			if err != nil {
				t.Fatal(err)
			}
			src, err := ghadapter.NewSource(client, adapter.Connection{Name: ghclient.DefaultOrigin, Owner: "jgchn", Scope: []string{repo}}, core.NewFakeClock(t0))
			if err != nil {
				t.Fatal(err)
			}
			w := adapter.Watch{Kind: ghcore.KindIssue, Agents: map[string]adapter.Grant{"a": {}}}
			poll := func() []int {
				t.Helper()
				var ctx context.Context
				ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				changes, err := src.Poll(ctx, w)
				if err != nil {
					t.Fatalf("Poll: %v", err)
				}
				var got []int
				for _, c := range changes {
					got = append(got, ghclient.RefOf(c.Key).Number)
				}
				return got
			}
			if got := poll(); !slices.Equal(got, []int{1}) {
				t.Errorf("first Poll's changes = %v, want [1]", got)
			}
			if got := poll(); !slices.Equal(got, []int{2, 3}) {
				t.Errorf("second Poll's changes = %v, want [2 3]", got)
			}
			if want := []string{"/repos/o/r/issues/1", "/repos/o/r/issues/2", "/repos/o/r/issues/3"}; !slices.Equal(snapped, want) {
				t.Errorf("snapshot requests %v, want %v", snapped, want)
			}
		})
	}
}

// A Poll that runs out of time before a repo still has the next Poll snapshot
// what w.Refresh names there, since the engine forgets w.Refresh after a Poll.
func TestPollOutOfTimeKeepsRefresh(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	item := func(n int) map[string]any {
		return map[string]any{"number": n, "updated_at": t0, "state": "open", "user": map[string]any{"login": "x"}}
	}
	listed := map[string][]any{"/repos/o/a/issues": {item(1)}, "/repos/o/b/issues": {item(5)}}
	var cancel context.CancelFunc
	stalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any = []any{}
		switch {
		case listed[r.URL.Path] != nil:
			body = listed[r.URL.Path]
		case !strings.HasSuffix(r.URL.Path, "/comments"):
			if !stalled && r.URL.Path == "/repos/o/a/issues/1" {
				stalled = true
				cancel()
				<-r.Context().Done()
				return
			}
			n, _ := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			body = item(n)
		}
		json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	client, err := ghclient.New(ghclient.Options{Owner: "jgchn", BaseURL: srv.URL, Tokens: ghclient.Tokens{Read: "r"}})
	if err != nil {
		t.Fatal(err)
	}
	src, err := ghadapter.NewSource(client, adapter.Connection{Name: ghclient.DefaultOrigin, Owner: "jgchn", Scope: []string{"o/a", "o/b"}}, core.NewFakeClock(t0))
	if err != nil {
		t.Fatal(err)
	}
	b5 := &ghclient.Issue{Origin: ghclient.DefaultOrigin, Repo: "o/b", Number: 5, State: "open", UpdatedAt: t0}
	w := adapter.Watch{Kind: ghcore.KindIssue, Agents: map[string]adapter.Grant{"a": {}},
		Last: map[core.SubjectKey]core.Snapshot{b5.Key(): b5}, Refresh: []core.SubjectKey{b5.Key()}}
	poll := func() []int {
		t.Helper()
		var ctx context.Context
		ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		changes, err := src.Poll(ctx, w)
		if err != nil {
			t.Fatalf("Poll: %v", err)
		}
		var got []int
		for _, c := range changes {
			got = append(got, ghclient.RefOf(c.Key).Number)
		}
		return got
	}
	if got := poll(); len(got) != 0 {
		t.Errorf("first Poll's changes = %v, want none", got)
	}
	w.Refresh = nil // as the engine does after each Poll
	if got := poll(); !slices.Equal(got, []int{1, 5}) {
		t.Errorf("second Poll's changes = %v, want [1 5]", got)
	}
}
