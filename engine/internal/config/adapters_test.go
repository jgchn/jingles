package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/engine/internal/adapter/builtintest"
)

// testAdapters are what these tests check config with: a fake adapter, so
// they need no real one, a stand-in for Slack, whose connections the alerts
// name, and stand-ins for the built-ins, which every config has. The real
// Slack's checks are its own tests'.
var testAdapters = append([]adapter.Info{adaptertest.Info(), slackStandIn}, builtintest.Infos()...)

var slackStandIn = adapter.Info{
	Name:         "slack",
	Capabilities: []adapter.Capability{adapter.CapAPI},
	Actions: func(adapter.Definitions) (adapter.Vocabulary, error) {
		return adapter.Vocabulary{Actions: map[string]adapter.ActionSpec{"slack.post": {Target: "webhook"}}}, nil
	},
	AlertTo: func(to string, d adapter.Definitions) error {
		if !slices.Contains(d.Secrets, to) {
			return fmt.Errorf("want one of the webhooks (%s), got %q", strings.Join(d.Secrets, ", "), to)
		}
		return nil
	},
}
