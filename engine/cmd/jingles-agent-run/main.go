// Command jingles-agent-run is a run pod's entrypoint: it prepares the run, runs
// claude or the agent's script, and always writes the run's result.json.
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
	code := runner.AgentRunMain(ctx)
	stop()
	os.Exit(code)
}
