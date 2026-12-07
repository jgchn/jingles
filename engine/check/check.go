// Package check is the controller's checks of config.yaml and the agent
// files, for a tool outside the engine module (deploy/configure) that checks
// them as the controller will before they deploy. It reaches each adapter
// over the RPC, through the client it is given, and links none.
package check

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/jgchn/jingles/adapterkit/remote"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
)

// The engine's types a checker reads: config.yaml as it parsed, what the
// adapters reported, and a loaded set of agent files.
type (
	Config   = config.Config
	Registry = engadapter.Registry
	AgentSet = agentfile.Set
)

// AdapterTokensDir is where the controller reads connection <conn>'s adapter
// token, as <dir>/<conn>/token.
const AdapterTokensDir = config.AdapterTokensDir

// SecretVolume is the pod volume of connection conn's Secret of role.
func SecretVolume(conn, role string) string { return config.SecretVolume(conn, role) }

// ParseConfig parses and validates config.yaml, with no adapter's part.
func ParseConfig(b []byte) (*Config, error) { return config.Parse(b) }

// Connections checks cfg's connections and grants with each connection's
// adapter, reached by client as the controller reaches its pod, and returns
// the checked config and the registry agent files are checked against. Its
// error names every connection that is off, every agent left out, and a bad
// alerts destination.
func Connections(ctx context.Context, cfg *Config, client func(conn, adp string) (*remote.Client, error)) (*Config, *Registry, error) {
	reg := &engadapter.Registry{}
	conns := &engadapter.Connections{Registry: reg, Adapters: cfg.Adapters, Client: client}
	conns.Discover(ctx)
	checked := cfg.Checked(ctx, conns)
	var errs []error
	for _, conn := range checked.Origins() {
		if err := checked.Off(conn); err != nil {
			errs = append(errs, err)
		}
	}
	for _, agent := range slices.Sorted(maps.Keys(cfg.Agents)) {
		if err := checked.Dropped(agent); err != nil {
			errs = append(errs, err)
		}
	}
	if err := checked.AlertsErr(); err != nil {
		errs = append(errs, err)
	}
	return checked, reg, errors.Join(errs...)
}

// LoadAgents loads the agent files in dir as the controller does, checked
// against reg's adapters.
func LoadAgents(dir string, reg *Registry) (*AgentSet, error) {
	return agentfile.LoadDir(dir, reg)
}
