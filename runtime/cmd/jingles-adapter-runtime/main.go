// Command jingles-adapter-runtime is the adapter runtime image's entrypoint:
// it builds and runs one connection's adapter from its ConfigMap (package
// supervisor).
package main

import "github.com/jgchn/jingles/runtime/supervisor"

func main() { supervisor.Main() }
