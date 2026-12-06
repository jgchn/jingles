// Package loadtest checks config.yaml and agent files written for GitHub, the
// examples in testdata and the shipped config/agents, as the core loaders read
// them with the real adapters. The core packages' own tests use a fake adapter.
package loadtest

import (
	"testing"

	"github.com/jgchn/jingles/adapters/github/ghconf"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/harness"
)

func parse(t *testing.T, b []byte) *harness.Config {
	t.Helper()
	cfg, err := harness.ParseConfig(t, b, ghadapter.Info(nil))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

// vocab is connection conn's actions and scopes as its GitHub API parses them.
func vocab(t *testing.T, cfg *harness.Config, conn string) *ghconf.Vocabulary {
	t.Helper()
	_, c, _ := cfg.AdapterConnection(conn)
	v, err := ghconf.Parse(c)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
