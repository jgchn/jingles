// Command jingles-llm-proxy is the run pod's LiteLLM sidecar, the only holder of
// the LiteLLM key.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/jgchn/jingles/engine/internal/runner"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := runner.LLMProxyMain(ctx, os.Stderr)
	stop()
	os.Exit(code)
}
