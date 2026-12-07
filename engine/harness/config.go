package harness

import (
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/engine"
)

// The engine's types a test reads or edits: config.yaml as it parsed, a
// grant and one of its entries, a loaded set of agent files and one agent,
// and what the adapters reported.
type (
	Config     = config.Config
	Grant      = config.Grant
	GrantEntry = config.GrantEntry
	AgentSet   = agentfile.Set
	Agent      = agentfile.Agent
	Registry   = engadapter.Registry
)

// The engine's timings and names a test waits on or expects.
const (
	Tick          = engine.Tick
	TimeoutGrace  = engine.TimeoutGrace
	LaunchBackoff = engine.LaunchBackoff
	MaxLaunches   = engine.MaxLaunches
	RetryEvery    = engine.RetryEvery
	TriggerNext   = engine.TriggerNext
	PingRejected  = engine.PingRejected
)

// RetryBackoff is the engine's wait before each retry of a failed run.
var RetryBackoff = engine.RetryBackoff

// ErrUnavailable is what a call to a connection whose adapter is not up
// wraps.
var ErrUnavailable = engadapter.ErrUnavailable

// ParseConfig is config.yaml text checked by infos' adapters, as the
// controller checks it. Its error names every connection that is off, every
// agent left out, and a bad alerts destination.
func ParseConfig(t testing.TB, text []byte, infos ...adapter.Info) (*Config, error) {
	t.Helper()
	return localtest.Parse(t, text, infos...)
}

// Adapters are infos as the controller hears them, each from a connection
// named after it: what agent files load with. They stop when t ends.
func Adapters(t testing.TB, infos ...adapter.Info) *Registry {
	reg, stop := loopback.Registry(infos...)
	t.Cleanup(stop)
	return reg
}

// LoadAgents loads agent files as the controller does; a nil reg checks no
// adapter's part, as a run pod loads them.
func LoadAgents(files map[string]string, reg *Registry) (*AgentSet, error) {
	return agentfile.Load(files, adapters(reg))
}

// LoadAgentDir loads the agent files in dir as LoadAgents does.
func LoadAgentDir(dir string, reg *Registry) (*AgentSet, error) {
	return agentfile.LoadDir(dir, adapters(reg))
}

// ParseAgent parses one agent file as LoadAgents does.
func ParseAgent(file, text string, reg *Registry) (*Agent, error) {
	return agentfile.Parse(file, text, adapters(reg))
}

// adapters is reg, or no adapters when it is nil.
func adapters(reg *Registry) agentfile.Adapters {
	if reg == nil {
		return nil
	}
	return reg
}

// RenderGrant is agent's grant on conn as its prompt sees it.
func RenderGrant(cfg *Config, agent, conn string) string { return engine.RenderGrant(cfg, agent, conn) }

// Well-known agent file names.
const (
	ClaudeMD      = agentfile.ClaudeMD
	ClusterPrompt = agentfile.ClusterPrompt
)
