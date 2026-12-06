// Command jingles-save saves what it reads on stdin into the worktree, as it
// came.
package main

import (
	"os"

	"github.com/jgchn/jingles/engine/internal/runner"
)

func main() {
	os.Exit(runner.SaveMain(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
