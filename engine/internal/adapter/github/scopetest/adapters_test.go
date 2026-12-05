package scopetest

import (
	"sync"

	"github.com/jgchn/jingles/engine/internal/adapter/all"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// testAdapters are every adapter as the controller hears it,
// which the agent files are checked against.
var testAdapters = sync.OnceValue(func() agentfile.Adapters {
	reg, _ := all.Registry()
	return reg
})
