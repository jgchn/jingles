// Package loadtest checks config.yaml and agent files written for GitHub, the
// design doc's examples and the shipped config/agents, as the core loaders read
// them with the real adapters. The core packages' own tests use a fake adapter.
package loadtest

import (
	"testing"

	_ "github.com/jgchn/jingles/engine/internal/adapter/all"
	"github.com/jgchn/jingles/engine/internal/config"
)

func parse(t *testing.T, b []byte) *config.Config {
	t.Helper()
	cfg, err := config.Parse(b)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}
