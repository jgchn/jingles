// Command jingles-npm-lock tells the deps Job whether npm ci may run in a project
// dir: exit 0 if so, else 1 with the reason on stdout.
package main

import (
	"os"

	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/sandbox"
)

func main() {
	os.Exit(sandbox.NpmLockMain(os.Args[1:], os.Stdout))
}
