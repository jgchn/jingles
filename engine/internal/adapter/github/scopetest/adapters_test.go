package scopetest

import (
	"sync"

	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// testAdapters are the compiled-in adapters as the controller hears them,
// which the agent files are checked against.
var testAdapters = sync.OnceValue(func() agentfile.Adapters {
	reg, _ := localtest.Registry("github", "jingles", "schedule", "slack")
	return reg
})
