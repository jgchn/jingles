// Command jingles-gh-get reads one GitHub API path through api-proxy.
package main

import (
	"context"
	"os"

	"github.com/jgchn/jingles/engine/internal/runner"
)

func main() {
	os.Exit(runner.GhGetMain(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
