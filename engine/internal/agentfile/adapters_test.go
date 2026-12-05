package agentfile

import (
	"sync"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/engine/internal/adapter/builtintest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
)

// testAdapters are a fake adapter, so these tests need no real one, and the
// schedule's stand-in, for the schedule-source tests, as the controller hears
// them. The schedule's own tests check what its options may be.
var testAdapters = sync.OnceValue(func() Adapters {
	reg, _ := loopback.Registry(adaptertest.Info(), builtintest.Schedule())
	return reg
})
