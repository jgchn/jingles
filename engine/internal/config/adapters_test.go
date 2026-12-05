package config

// A fake adapter, so these tests need no real one, and Slack for its connection.
import (
	_ "github.com/jgchn/jingles/adapterkit/adaptertest"
	_ "github.com/jgchn/jingles/engine/internal/adapter/slack"
)
