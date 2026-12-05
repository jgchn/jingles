package agentfile

import (
	"sync"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/schedule"
)

// testAdapters are a fake adapter, so these tests need no real one, and the
// schedule, whose options the schedule-source tests check through the agent
// file, as the controller hears them.
var testAdapters = sync.OnceValue(func() Adapters {
	reg, _ := localtest.Registry(adaptertest.Name, schedule.Name)
	return reg
})
