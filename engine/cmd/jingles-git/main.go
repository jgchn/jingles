// Command jingles-git runs the git subcommands an agent may use in its worktree.
package main

import (
	"os"

	"github.com/jgchn/jingles/engine/internal/runner"
)

func main() {
	os.Exit(runner.GitMain(os.Args[1:], os.Stdout, os.Stderr))
}
