// Command jingles-gh calls GitHub's REST and GraphQL APIs through api-proxy.
package main

import (
	"context"
	"os"

	"github.com/jgchn/jingles/adapters/github/runpod"
)

func main() {
	os.Exit(runpod.GhMain(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
