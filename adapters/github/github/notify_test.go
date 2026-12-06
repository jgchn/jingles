package github_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
)

type fakeAPI struct {
	ghadapter.API // only REST is called
	reqs          []ghcore.RESTRequest
}

func (f *fakeAPI) REST(_ context.Context, r ghcore.RESTRequest) (*ghcore.Response, error) {
	f.reqs = append(f.reqs, r)
	return &ghcore.Response{Status: 201}, nil
}

// An alert on a GitHub connection is a comment on its alerts: issue.
func TestNotifyCommentsOnTheIssue(t *testing.T) {
	c := adapter.Connection{Name: "github", Owner: "jgchn", Scope: []string{"inference-sim/inference-sim"}}
	gh := &fakeAPI{}
	n, err := ghadapter.New(c, gh, ghadapter.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Notify(context.Background(), "jgchn/jingles#1", "Fixer blocked"); err != nil {
		t.Fatal(err)
	}
	if len(gh.reqs) != 1 || gh.reqs[0].Path != "/repos/jgchn/jingles/issues/1/comments" ||
		gh.reqs[0].Token != ghcore.TokenWrite || !strings.Contains(string(gh.reqs[0].Body), "Fixer blocked") {
		t.Errorf("requests = %+v", gh.reqs)
	}
}
