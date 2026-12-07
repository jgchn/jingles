// Package podrun is a run pod's runner (jingles-agent-run's logic), for tests
// outside the engine module that run a launched run's pod in process. It
// names no adapter, and the controller links none of it.
package podrun

import (
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/runner"
)

// AgentRun is one run as its pod runs it: Run prepares it, runs claude or
// the agent's script, and returns its result. Its Config is config.yaml as
// it parsed (harness.Config).
type AgentRun = runner.AgentRun

// Worktree is a claude agent's checkout, cloned from its subject's read-only
// checkout source.
type Worktree = runner.Worktree

// WriteResult writes res as runDir's result file, as the pod does at its end.
func WriteResult(runDir string, res core.RunResult) error { return runner.WriteResult(runDir, res) }
