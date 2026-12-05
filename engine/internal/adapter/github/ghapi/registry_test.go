package ghapi

import (
	"sync"

	ghadapter "github.com/jgchn/jingles/engine/internal/adapter/github"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// testAdapters are the GitHub adapter as the controller hears it,
// which the agent files are checked against.
var testAdapters = sync.OnceValue(func() agentfile.Adapters {
	reg, _ := loopback.Registry(ghadapter.Info(nil))
	return reg
})
