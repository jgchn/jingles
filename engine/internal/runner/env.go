// Package runner is everything that runs inside a run's pod: jingles-agent-run,
// which prepares the run and starts claude or a script, and the helpers the agent
// calls (jingles-gh, jingles-gh-get, jingles-git, jingles-push, sandbox-run), plus
// the LLM sidecar. The helpers are the agent's only way out of its pod; none of
// them holds a GitHub token.
package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Environment variables beyond core's contract that the launcher sets, copied
// from engine/internal/k8s (launcher.go) until they move to core: importing k8s
// would pull client-go into every helper.
const (
	EnvAgentsDir   = "JINGLES_AGENTS_DIR" // the pinned agents ConfigMap
	EnvMirror      = "JINGLES_MIRROR"     // the subject repo's read-only mirror, with a checkout
	EnvModel       = "JINGLES_MODEL"      // already alias-translated
	EnvLiteLLMKey  = "LITELLM_KEY"        // only in the llm-proxy sidecar's env
	EnvLLMUpstream = "JINGLES_LLM_UPSTREAM"
)

// DefaultAgentsDir is k8s.AgentsDir, for when EnvAgentsDir is unset.
const DefaultAgentsDir = "/etc/jingles-agents"

// Set by jingles-agent-run for the agent's children (the helpers), so internal
// to this package.
const (
	EnvCheckout  = "JINGLES_CHECKOUT"   // none, read, or write: jingles-git writes and jingles-push need write
	EnvStartHead = "JINGLES_START_HEAD" // the commit the worktree was checked out at
)

// secretEnv never reaches claude or a script: their tools would see it. The
// launcher sets none of these in an agent pod; this is defense in depth.
var secretEnv = []string{"GITHUB_TOKEN", "GITHUB_READ_TOKEN", EnvLiteLLMKey, "JINGLES_RUN_TOKEN"}

// Exit codes the helpers share, so an agent can tell a refusal from a failure.
const (
	ExitFailed  = 1 // an HTTP error or a git failure
	ExitUsage   = 2 // arguments or environment the helper does not accept
	ExitRefused = 3 // api-proxy refused the call (core.Refusal)
)

// MirrorDir is a repo's read-only mirror under the data dir.
func MirrorDir(dataDir, repo string) string {
	return filepath.Join(dataDir, "mirrors", repo+".git")
}

// WorktreeDir is a subject's worktree under the data dir.
func WorktreeDir(dataDir, repo string, number int) string {
	return filepath.Join(dataDir, "worktrees", repo, strconv.Itoa(number))
}

// ReadToken reads a run token file; an empty file is an error, so a helper never
// sends an empty bearer token.
func ReadToken(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("$%s is not set", core.EnvTokenFile)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("the run token file is empty")
	}
	return tok, nil
}

// requireEnv returns the named variables, or an error naming the first unset one.
func requireEnv(names ...string) ([]string, error) {
	out := make([]string, len(names))
	for i, n := range names {
		if out[i] = os.Getenv(n); out[i] == "" {
			return nil, fmt.Errorf("$%s is not set", n)
		}
	}
	return out, nil
}
