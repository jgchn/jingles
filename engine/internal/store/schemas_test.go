package store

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

// testAdapters are the fake, the full fake, whose kind has every schema type,
// and a stand-in for the GitHub adapter of the subject key migration's rows.
var testAdapters = []adapter.Info{adaptertest.Info(), adaptertest.FullInfo(nil), {
	Name: "github", Capabilities: []adapter.Capability{adapter.CapSource},
	Kinds: []adapter.KindSchema{{Kind: core.KindPR, Fields: ghFields}, {Kind: core.KindIssue, Fields: ghFields}},
}}

var ghFields = map[string]adapter.Type{"state": adapter.String, "author": adapter.String}
