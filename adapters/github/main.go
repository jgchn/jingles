// Command github is the GitHub adapter's process: it serves the adapter over the
// RPC (adapterkit/serve), as the adapter runtime builds and runs it from its
// ConfigMap.
package main

import (
	"github.com/jgchn/jingles/adapterkit/serve"
	"github.com/jgchn/jingles/adapters/github/wire"
)

func main() { serve.Main(wire.Info) }
