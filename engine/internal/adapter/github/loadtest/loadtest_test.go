// Package loadtest checks config.yaml and agent files written for GitHub, the
// design doc's examples and the shipped config/agents, as the core loaders read
// them with the real adapters. The core packages' own tests use a fake adapter.
package loadtest

import (
	"testing"

	"github.com/jgchn/jingles/engine/internal/adapter/all"
	"github.com/jgchn/jingles/engine/internal/adapter/github/ghconf"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/config"
)

func parse(t *testing.T, b []byte) *config.Config {
	t.Helper()
	cfg, err := localtest.Parse(t, b, all.Infos...)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

// vocab is connection conn's actions and scopes as its GitHub API parses them.
func vocab(t *testing.T, cfg *config.Config, conn string) *ghconf.Vocabulary {
	t.Helper()
	_, c, _ := cfg.AdapterConnection(conn)
	v, err := ghconf.Parse(c)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
