package scopetest

import (
	"testing"

	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/harness"
)

// testAdapters are the GitHub adapter as the controller hears it, which the
// agent files are checked against.
func testAdapters(t *testing.T) *harness.Registry { return harness.Adapters(t, ghadapter.Info(nil)) }
