package wire

import (
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

func TestIssueBranch(t *testing.T) {
	issue := &core.Run{Subject: ghclient.Key("github", ghcore.KindIssue, "o/r", 12)}
	if re := IssueBranch(issue); re == nil || !re.MatchString("jingles/issue-12") || re.MatchString("jingles/issue-123") {
		t.Errorf("issue pattern = %v", re)
	}
	if re := IssueBranch(&core.Run{Subject: ghclient.Key("github", ghcore.KindPR, "o/r", 12)}); re != nil {
		t.Errorf("a PR may create a branch: %v", re)
	}
}

// The github connection takes a token its Secrets do not mount from the
// environment; others do not.
func TestEnvSecrets(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "env-write")
	t.Setenv("GITHUB_PUBLIC_TOKEN", "env-public")
	t.Setenv("GITHUB_READ_TOKEN", "")
	mounted := map[string][]byte{"write": []byte("mounted")}
	c := withEnvSecrets(adapter.Connection{Name: "github", Secrets: mounted})
	if string(c.Secrets["write"]) != "mounted" || string(c.Secrets["public"]) != "env-public" || c.Secrets["read"] != nil {
		t.Errorf("github's secrets = %q", c.Secrets)
	}
	if len(mounted) != 1 {
		t.Errorf("the Connection's own map changed: %q", mounted)
	}
	if c := withEnvSecrets(adapter.Connection{Name: "github-b"}); c.Secrets != nil {
		t.Errorf("github-b's secrets = %q", c.Secrets)
	}
}

// The environment's URLs fill in what a connection's settings leave out.
func TestEnvURLs(t *testing.T) {
	t.Setenv(EnvAPIURL, "http://fake")
	t.Setenv(EnvGitURL, "")
	own := map[string]any{"git_url": "file:///remotes"}
	c := withEnvURLs(adapter.Connection{Settings: own})
	if c.Settings["api_url"] != "http://fake" || c.Settings["git_url"] != "file:///remotes" || len(own) != 1 {
		t.Errorf("settings = %v (own %v)", c.Settings, own)
	}
	t.Setenv(EnvAPIURL, "")
	if c := withEnvURLs(adapter.Connection{}); c.Settings != nil {
		t.Errorf("settings = %v", c.Settings)
	}
}
