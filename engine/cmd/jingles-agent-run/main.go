// Command jingles-agent-run is a run pod's entrypoint: it prepares the run, runs
// claude or the agent's script, and always writes the run's result.json.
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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := runner.AgentRunMain(ctx)
	stop()
	os.Exit(code)
}
