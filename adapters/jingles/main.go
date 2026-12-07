// Command jingles is the jingles adapter's process: it serves the adapter over the
// RPC (adapterkit/serve), as the adapter runtime builds and runs it from its
// ConfigMap.
package main

import (
	"github.com/jgchn/jingles/adapterkit/serve"
	"github.com/jgchn/jingles/adapters/jingles/jingles"
)

func main() { serve.Main(jingles.Info) }
