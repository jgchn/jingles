// Command jingles-push bundles the run's new commits and asks api-proxy to push them.
package main

import (
	"context"
	"os"

	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/runner"
)

func main() {
	os.Exit(runner.PushMain(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
