package store

import (
	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
)

// testSchemas reads snapshots with the schemas of the adapters these tests
// register, as if each had reported itself.
func testSchemas(key core.SubjectKey) (adapter.KindSchema, error) {
	var infos []rpc.Info
	for _, name := range adapter.Names() {
		info, _ := adapter.Lookup(name)
		infos = append(infos, rpc.InfoOf(*info))
	}
	return engadapter.NewRegistry(infos...).Schema(key)
}
