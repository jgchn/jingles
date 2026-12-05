package agentfile

// A fake adapter, so these tests need no real one, and the schedule, whose
// options the schedule-source tests check through the agent file.
import (
	_ "github.com/jgchn/jingles/adapterkit/adaptertest"
	_ "github.com/jgchn/jingles/engine/internal/adapter/schedule"
)
