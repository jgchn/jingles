package wire_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/conformance"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/yamlutil"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/githubtest"
	"github.com/jgchn/jingles/adapters/github/markers"
	"github.com/jgchn/jingles/adapters/github/wire"
)

const (
	repo  = "inference-sim/inference-sim"
	owner = "jgchn"
	conn  = "gh" // not github, which also takes tokens from the environment
)

// shipped are the github connection's actions and scopes in the shipped
// grants, as config.yaml carries them to the adapter.
func shipped(t *testing.T) (actions, scopes map[string]json.RawMessage) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "agents", "grants", "core.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Connections map[string]struct {
			Actions map[string]yaml.Node `yaml:"actions"`
			Scopes  map[string]yaml.Node `yaml:"scopes"`
		} `yaml:"connections"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	raw := func(nodes map[string]yaml.Node) map[string]json.RawMessage {
		out := map[string]json.RawMessage{}
		for name, n := range nodes {
			if out[name], err = yamlutil.JSON(&n); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	gh := doc.Connections["github"]
	return raw(gh.Actions), raw(gh.Scopes)
}

// The adapter as its pod runs it, over the fake GitHub: the API at api_url,
// the mirrors cloned over git's HTTP at git_url.
func TestConformance(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	bare := githubtest.InitRepo(remotes, repo)
	githubtest.Branch(bare, "fix", map[string]string{"route.go": "package sim\n"})
	fake := githubtest.New(githubtest.Options{Repo: repo, Owner: owner, Remotes: remotes})
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	pr := fake.AddPR("alice", "Fix routing", "", "fix")
	fake.Change(pr, func(s *githubtest.Subject) { s.RequestReview(owner, time.Now()) })
	issue := fake.AddIssue("bob", "Crash on negative n")
	closed := fake.AddIssue("carol", "Old crash")
	fake.Close(closed)
	head := fake.Head(pr)
	old := "0123456789abcdef0123456789abcdef01234567"
	stale := fake.AddReview(pr, "APPROVED", old, markers.WithMarker("Looks good.", markers.Marker{Agent: "pr-reviewer", Run: 9, Call: 1, SHA: old}))

	settings, err := ghadapter.CheckSettings(map[string]any{"repos": []any{repo}, "posting": map[string]any{"default": "auto"}})
	if err != nil {
		t.Fatal(err)
	}
	values := maps.Clone(settings)
	values["ci_rerunner"] = map[string]any{"max_reruns": 3}
	values["issues"] = map[string]any{"repos": map[string]any{}}
	settings["api_url"], settings["git_url"] = srv.URL, srv.URL+githubtest.GitPath

	actions, scopes := shipped(t)
	key := func(kind core.SubjectKind, n int) core.SubjectKey { return ghclient.Key(conn, kind, repo, n) }
	prKey := key(ghcore.KindPR, pr)
	h := adaptertest.NewHost()
	run := func(id int64, agent string) *core.Run {
		r := &core.Run{ID: id, Agent: agent, Subject: prKey, Version: head, Status: core.RunRunning}
		h.AddRun(r)
		return r
	}
	get := func(r *core.Run, path string) adapter.Call {
		return adapter.Call{Run: r, Method: http.MethodGet, Path: path}
	}
	reads := func(actions ...string) adapter.Grant {
		g := adapter.Grant{Agent: "pr-reviewer"}
		for _, a := range actions {
			g.Read = append(g.Read, adapter.Act{Action: a})
		}
		return g
	}
	reviewer := run(1, "pr-reviewer")
	fixer := run(2, "pr-fixer")
	comment := adapter.Grant{Agent: "pr-fixer", Act: []adapter.Act{{Action: "pr.comment", Max: 1}}}
	pulls := "/repos/" + repo + "/pulls/"
	watch := func(kind core.SubjectKind) adapter.Watch {
		return adapter.Watch{Kind: kind, Agents: map[string]adapter.Grant{"pr-reviewer": {Agent: "pr-reviewer"}}}
	}
	has := func(changes []adapter.Change, k core.SubjectKey) core.Snapshot {
		for _, c := range changes {
			if c.Key == k {
				return c.New
			}
		}
		return nil
	}

	conformance.Run(t, conformance.Config{
		Info: wire.Info,
		Connection: adapter.Connection{
			Name: conn, Owner: owner, Repos: []string{repo}, Settings: settings, Values: values,
			Secrets: map[string][]byte{"write": []byte("write-token"), "read": []byte("read-token")},
			Actions: actions, Scopes: scopes,
			DataDir: filepath.Join(root, "data"), RunsDir: filepath.Join(root, "runs"),
		},
		Host: h,
		Polls: []conformance.Poll{
			{Name: "pr", Watch: watch(ghcore.KindPR), Check: func(t *testing.T, first, _ []adapter.Change) {
				if s := has(first, prKey); s == nil || s.Version() != head {
					t.Errorf("the PR at %s is not listed: %+v", head, first)
				}
			}},
			{Name: "pr pushed", Watch: watch(ghcore.KindPR),
				Between: func(*testing.T) {
					githubtest.Branch(bare, "fix", map[string]string{"route.go": "package sim // fixed\n"})
				},
				Check: func(t *testing.T, _, second []adapter.Change) {
					if s := has(second, prKey); s == nil || s.Version() == head || s.Version() != fake.Head(pr) {
						t.Errorf("the push is not a new version: %+v", second)
					}
				}},
			{Name: "issue refreshed", Watch: watch(ghcore.KindIssue), Refresh: true, Check: func(t *testing.T, first, _ []adapter.Change) {
				if s := has(first, key(ghcore.KindIssue, issue)); s == nil || !s.Open() {
					t.Errorf("the open issue is not listed: %+v", first)
				}
			}},
			{Name: "issue closed within", Watch: func() adapter.Watch { w := watch(ghcore.KindIssue); w.ClosedWithin = 24 * time.Hour; return w }(),
				Check: func(t *testing.T, first, _ []adapter.Change) {
					if s := has(first, key(ghcore.KindIssue, closed)); s == nil || s.Open() {
						t.Errorf("the closed issue is not listed closed: %+v", first)
					}
				}},
		},
		Calls: []conformance.Call{
			{Name: "a granted read", Call: get(reviewer, pulls+"1"), Grant: reads("pr.read"), Action: "pr.read"},
			{Name: "a read not granted", Call: get(reviewer, pulls+"1/files"), Grant: reads("pr.read"), Action: "pr.files.read", Refused: true},
			{Name: "a read off the subject", Call: get(reviewer, "/repos/"+repo+"/issues/2"), Grant: reads("issue.read"), Action: "issue.read", Refused: true},
			{Name: "no action", Call: adapter.Call{Run: reviewer, Method: http.MethodDelete, Path: "/repos/" + repo}, Grant: reads("repo.read"), Refused: true},
			{Name: "a comment past its max", Grant: comment, Action: "pr.comment", Refused: true, Times: 2,
				Call: adapter.Call{Run: fixer, Method: http.MethodPost, Path: "/repos/" + repo + "/issues/1/comments", Body: []byte(`{"body": "Fixed."}`)}},
		},
		Runs: []adapter.Run{{ID: 1, Agent: "pr-reviewer", Subject: prKey, Version: head, Worktree: filepath.Join(root, "wt", "1")}},
		Ends: []conformance.End{{
			Name: "dismiss a stale approval", Action: "github.dismiss_stale_approvals",
			Run: adapter.Run{ID: 1, Agent: "pr-reviewer", Subject: prKey, Version: head},
			Check: func(t *testing.T) {
				if rv := fake.Reviews(pr); len(rv) != 1 || rv[0]["id"] != stale || rv[0]["state"] != "DISMISSED" {
					t.Errorf("reviews %v", rv)
				}
			},
		}},
		Notifies: []conformance.Notify{{
			Name: "on the alert issue", To: "jgchn/jingles#1", Text: "Ready to merge",
			Check: func(t *testing.T) {
				if !slices.ContainsFunc(fake.Writes(), func(c githubtest.Call) bool {
					return c.Path == "/repos/jgchn/jingles/issues/1/comments" && c.Body["body"] == "Ready to merge" && c.Auth == "Bearer write-token"
				}) {
					t.Errorf("writes %+v", fake.Writes())
				}
			},
		}},
	})
}
