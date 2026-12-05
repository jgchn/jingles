// Command jingles-git runs the git subcommands an agent may use in its worktree.
package main

import (
	"os"

	"github.com/jgchn/jingles/engine/internal/runpod/github"
)

func main() {
	os.Exit(github.GitMain(os.Args[1:], os.Stdout, os.Stderr))
}
