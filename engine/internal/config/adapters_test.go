package config

// A fake adapter, so these tests need no real one, Slack for its connection,
// and the built-ins, which every config has.
import (
	_ "github.com/jgchn/jingles/adapterkit/adaptertest"
	_ "github.com/jgchn/jingles/engine/internal/adapter/jingles"
	_ "github.com/jgchn/jingles/engine/internal/adapter/schedule"
	_ "github.com/jgchn/jingles/engine/internal/adapter/slack"
)
