// Package runner is the generic part of what runs inside a run's pod:
// jingles-agent-run, which prepares the run (the worktree checkout included) and
// starts claude or a script, sandbox-run, and the LLM sidecar. The tools an
// agent calls are the agent's only way out of its pod; none of them holds an
// adapter's token. What the tools share (the api-proxy client, exit codes) is
// adapterkit/podkit.
package runner

import (
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
)

// DefaultAgentsDir is k8s.AgentsDir, for when core.EnvAgentsDir is unset.
const DefaultAgentsDir = "/etc/jingles-agents"

// secretSuffixes and secretNames name what never reaches claude or a script:
// their tools would see it, and so does every name core.EnvSecretEnv lists
// (ChildEnv). The launcher sets none of these in an agent pod; this is defense
// in depth.
var (
	secretSuffixes = []string{"_TOKEN", "_SECRET", "_KEY"}
	secretNames    = []string{core.EnvLiteLLMKey, "JINGLES_RUN_TOKEN"}
)

// isSecretEnv reports whether the variable k is a secret by its name.
func isSecretEnv(k string) bool {
	for _, s := range secretSuffixes {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	for _, n := range secretNames {
		if k == n {
			return true
		}
	}
	return false
}
