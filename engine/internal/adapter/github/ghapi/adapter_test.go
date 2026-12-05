package ghapi

import (
	"github.com/jgchn/jingles/adapterkit/adapter"
	ghadapter "github.com/jgchn/jingles/engine/internal/adapter/github"
)

// The adapter's Info, which wire registers in the controller; wire builds on
// this package, so its tests cannot import it.
func init() { adapter.Register(ghadapter.Info(nil)) }
