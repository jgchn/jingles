// Command jingles-llm-proxy is the run pod's LiteLLM sidecar, the only holder of
// the LiteLLM key. With --check it is the sidecar's probe: exit 0 once it listens.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/runner"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--check" {
		os.Exit(runner.LLMProxyCheck(os.Stderr))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := runner.LLMProxyMain(ctx, os.Stderr)
	stop()
	os.Exit(code)
}
