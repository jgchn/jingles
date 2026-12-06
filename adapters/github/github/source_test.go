package github_test

import (
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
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
