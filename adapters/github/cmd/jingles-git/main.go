// Command jingles-git runs the git subcommands an agent may use in its worktree.
package main

import (
	"os"

	"github.com/jgchn/jingles/adapters/github/runpod"
)

func main() {
	os.Exit(runpod.GitMain(os.Args[1:], os.Stdout, os.Stderr))
}
