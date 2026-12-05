// Command jingles-git runs the git subcommands an agent may use in its worktree.
package main

import (
	"os"

	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/adapter/github/pod"
)

func main() {
	os.Exit(pod.GitMain(os.Args[1:], os.Stdout, os.Stderr))
}
