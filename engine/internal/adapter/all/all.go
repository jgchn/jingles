// Package all lists every adapter, for the tests that run the engine with
// them; the controller links none.
package all

import (
	"github.com/jgchn/jingles/adapterkit/adapter"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/adapter/github/wire"
	"github.com/jgchn/jingles/engine/internal/adapter/jingles"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/adapter/schedule"
	"github.com/jgchn/jingles/engine/internal/adapter/slack"
)

// Infos are every adapter.
var Infos = []adapter.Info{wire.Info, jingles.Info, schedule.Info, slack.Info}

// Registry is a registry of every adapter as the controller hears it; close
// stops them.
func Registry() (reg *engadapter.Registry, close func()) { return loopback.Registry(Infos...) }
