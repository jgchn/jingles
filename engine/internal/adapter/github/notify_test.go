package github_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	ghadapter "github.com/jgchn/jingles/engine/internal/adapter/github"
	_ "github.com/jgchn/jingles/engine/internal/adapter/github/wire" // registers the adapter
	alertsink "github.com/jgchn/jingles/engine/internal/alert"
	"github.com/jgchn/jingles/engine/internal/config"
)

type fakeAPI struct {
	ghadapter.API // only REST is called
	reqs          []core.RESTRequest
}

func (f *fakeAPI) REST(_ context.Context, r core.RESTRequest) (*core.Response, error) {
	f.reqs = append(f.reqs, r)
	return &core.Response{Status: 201}, nil
}

// An alert on a GitHub connection is a comment on its alerts: issue.
func TestPingsGoThroughTheGitHubConnection(t *testing.T) {
	cfg, err := config.Parse([]byte(`
owner: jgchn
connections:
  github:
    adapter: github
    repos: [inference-sim/inference-sim]
llm: { base_url: http://litellm }
images: { agent: a, sandbox: s }
alerts: { connection: github, issue: "jgchn/jingles#1" }
`))
	if err != nil {
		t.Fatal(err)
	}
	_, c, _ := cfg.AdapterConnection("github")
	gh := &fakeAPI{}
	n, err := ghadapter.New(c, gh, ghadapter.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	s := &alertsink.Sink{Config: func() *config.Config { return cfg }, Notifier: func(context.Context, string) (adapter.Notifier, error) { return n, nil }}
	if err := s.Send(context.Background(), core.Alert{Kind: "blocked", Text: "Fixer blocked"}); err != nil {
		t.Fatal(err)
	}
	if len(gh.reqs) != 1 || gh.reqs[0].Path != "/repos/jgchn/jingles/issues/1/comments" ||
		gh.reqs[0].Token != core.TokenWrite || !strings.Contains(string(gh.reqs[0].Body), "Fixer blocked") {
		t.Errorf("requests = %+v", gh.reqs)
	}
}
