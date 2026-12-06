// Command jingles-push bundles the run's new commits and asks api-proxy to push them.
package main

import (
	"context"
	"os"

	"github.com/jgchn/jingles/adapters/github/runpod"
)

func main() {
	os.Exit(runpod.PushMain(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
