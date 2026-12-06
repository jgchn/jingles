package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
)

// testAdapters are what these tests check config with: a fake adapter, so
// they need no real one, a stand-in for a chat adapter, whose connections the
// alerts name, and a made-up built-in.
var testAdapters = []adapter.Info{adaptertest.Info(), chatStandIn, ledgerStandIn}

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

var chatStandIn = adapter.Info{
	Name:         "chat",
	Capabilities: []adapter.Capability{adapter.CapAPI},
	Actions: func(adapter.Definitions) (adapter.Vocabulary, error) {
		return adapter.Vocabulary{Actions: map[string]adapter.ActionSpec{"chat.post": {Target: "webhook"}}}, nil
	},
	AlertTo: func(to string, d adapter.Definitions) error {
		if !slices.Contains(d.Secrets, to) {
			return fmt.Errorf("want one of the webhooks (%s), got %q", strings.Join(d.Secrets, ", "), to)
		}
		return nil
	},
}
