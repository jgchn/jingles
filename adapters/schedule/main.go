// Command schedule is the schedule adapter's process: it serves the adapter over the
// RPC (adapterkit/serve), as the adapter runtime builds and runs it from its
// ConfigMap.
package main

import (
	"github.com/jgchn/jingles/adapterkit/serve"
	"github.com/jgchn/jingles/adapters/schedule/schedule"
)

func main() { serve.Main(schedule.Info) }
