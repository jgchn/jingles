// Command jingles-gh-get reads one GitHub API path through api-proxy.
package main

import (
	"context"
	"os"

	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/runpod/github"
)

func main() {
	os.Exit(github.GhGetMain(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
