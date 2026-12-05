// Command sandbox-run runs a command on a copy of the worktree in a sandbox pod.
package main

import (
	"context"
	"os"

	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/runner"
)

func main() {
	os.Exit(runner.SandboxMain(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
