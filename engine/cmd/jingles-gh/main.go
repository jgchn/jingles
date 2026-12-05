// Command jingles-gh calls GitHub's REST and GraphQL APIs through api-proxy.
package main

import (
	"context"
	"os"

	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/adapter/github/pod"
)

func main() {
	os.Exit(pod.GhMain(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
