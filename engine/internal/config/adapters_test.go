package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
)

// testAdapters are what these tests check config with: a fake adapter, so
// they need no real one, and a stand-in for Slack, whose connections the
// alerts name. The real Slack's checks are its own tests'.
var testAdapters = []adapter.Info{adaptertest.Info(), slackStandIn, ledgerStandIn}

// ledgerStandIn is a made-up built-in adapter: an API with no secrets, whose
// connection is named after it.
var ledgerStandIn = adapter.Info{
	Name:         "ledger",
	Capabilities: []adapter.Capability{adapter.CapAPI},
	Builtin:      true,
	Actions: func(adapter.Definitions) (adapter.Vocabulary, error) {
		return adapter.Vocabulary{Actions: map[string]adapter.ActionSpec{"ledger.read": {Read: true, Target: "engine"}}}, nil
	},
}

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
