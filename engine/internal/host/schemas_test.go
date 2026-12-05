package host

import (
	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
)

// testSchemas reads snapshots with the schemas of testAdapters, as if each had
// reported itself.
func testSchemas(key core.SubjectKey) (adapter.KindSchema, error) {
	var infos []rpc.Info
	for _, info := range testAdapters {
		infos = append(infos, rpc.InfoOf(info))
	}
	return engadapter.NewRegistry(infos...).Schema(key)
}

// testAdapters are the fake and the full fake, whose snapshots the store reads
// with its kind's schema.
var testAdapters = []adapter.Info{adaptertest.Info(), adaptertest.FullInfo(nil)}
