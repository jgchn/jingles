// Command jingles-gh-get reads one GitHub API path through api-proxy.
package main

import (
	"context"
	"os"

	"github.com/jgchn/jingles/engine/internal/runpod/github"
)

func main() {
	os.Exit(github.GhGetMain(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
