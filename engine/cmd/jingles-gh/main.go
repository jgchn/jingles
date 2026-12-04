// Command jingles-gh calls GitHub's REST and GraphQL APIs through api-proxy.
package main

import (
	"context"
	"os"

	"github.com/jgchn/jingles/engine/internal/runner"
)

func main() {
	os.Exit(runner.GhMain(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
