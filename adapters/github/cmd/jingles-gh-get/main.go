// Command jingles-gh-get reads one GitHub API path through api-proxy.
package main

import (
	"context"
	"os"

	"github.com/jgchn/jingles/adapters/github/runpod"
)

func main() {
	os.Exit(runpod.GhGetMain(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
