package loadtest

import (
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/policy"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/harness"
)

// twoConnections is a config.yaml with two GitHub connections, the second with
// no settings of its own and its repos under the deprecated repos:.
const twoConnections = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  github:
    adapter: github
    scope: [inference-sim/inference-sim]
    settings:
      posting: { default: manual, auto_authors: [jgchn] }
      review: { approve: true, ignore_checks: [codecov/patch] }
  github-jgchn:
    adapter: github
    repos: [jgchn/jingles]
`

// TestGitHubSettings: the GitHub adapter checks its connections' settings and
// fills in their defaults when config.yaml loads, and config checks GitHub alerts.
func TestGitHubSettings(t *testing.T) {
	for _, tt := range []struct{ name, old, new, want string }{
		{"a bad repo", "[jgchn/jingles]", "[jgchn]", "scope[0]: want a repo, owner/name"},
		{"a connection without repos", "    repos: [jgchn/jingles]\n", "", "connections.github-jgchn: scope: list at least one repo"},
		{"repos in settings", "      review: { approve: true,", "      repos: [o/r]\n      review: { approve: true,", "settings.repos: a connection's repos are its scope:"},
		{"a bad posting mode", "posting: { default: manual,", "posting: { default: sometimes,", `settings.posting.default: must be manual or auto, got "sometimes"`},
		{"an unknown setting", "review: { approve: true,", "review: { aprove: true,", `unknown field "aprove"`},
		{"alerts without an issue", "connections:\n", "alerts: { connection: github }\nconnections:\n", "alerts.to: required"},
		{"alerts to no issue", "connections:\n", "alerts: { connection: github, to: jingles }\nconnections:\n", "alerts.to: "},
		{"alerts to an issue, deprecated", "connections:\n", "alerts: { connection: github, issue: jgchn/jingles }\nconnections:\n", "alerts.to: "},
	} {
		y := strings.Replace(twoConnections, tt.old, tt.new, 1)
		if y == twoConnections {
			t.Fatalf("%s: %q not found", tt.name, tt.old)
		}
		if _, err := harness.ParseConfig(t, []byte(y), ghadapter.Info(nil)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
	cfg := parse(t, []byte(twoConnections))
	if v, _ := cfg.Lookup("github-jgchn", "posting.default"); v != "manual" {
		t.Errorf("config.posting.default on github-jgchn = %v, want the adapter's default", v)
	}
	// CEL's config and a run's context read the scope as the repos too.
	for _, key := range []string{"scope", "repos"} {
		if v, _ := policy.StringList(cfg.Values("github-jgchn"), key); len(v) != 1 || v[0] != "jgchn/jingles" {
			t.Errorf("config.%s on github-jgchn = %v", key, v)
		}
	}
}
