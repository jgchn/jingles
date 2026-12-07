package core

import (
	"errors"
	"path/filepath"
)

// Run-pod tools an adapter ships (adapter.Info.Tools). Connection conn's
// adapter pod builds them into ToolsDir(AdapterCacheDir(dataDir, conn))/<key>,
// one file per tool name, and points the ToolsCurrent link there once all are
// built. A run's pod mounts one key's directory read-only at
// ToolsMountDir/<conn>, which jingles-agent-run puts first on its children's
// PATH.
const (
	ToolsCurrent  = "current"
	ToolsMountDir = "/opt/jingles/tools"
	// EnvTools is the JSON list of the run's tools ([]RunTool), whose allow
	// rules the agent's permissions take.
	EnvTools = "JINGLES_TOOLS"
	// EnvToolsPath is the run's tool directories, ":"-separated.
	EnvToolsPath = "JINGLES_TOOLS_PATH"
	// EnvSecretEnv is the ","-separated variable names a run pod strips from
	// what the agent sees, beyond the engine's patterns: every adapter's
	// Info.SecretEnv.
	EnvSecretEnv = "JINGLES_SECRET_ENV"
)

// AdapterCacheDir is connection conn's adapter cache on the data dir: its
// built binaries, Go caches, and tools.
func AdapterCacheDir(dataDir, conn string) string {
	return filepath.Join(dataDir, "cache", "adapters", conn)
}

// ToolsDir is where an adapter cache keeps its built tools, a directory per key.
func ToolsDir(cacheDir string) string { return filepath.Join(cacheDir, "tools") }

// RunTool is one tool a run gets: its name on PATH and its Bash allow rules.
type RunTool struct {
	Name  string   `json:"name"`
	Allow []string `json:"allow"`
	// Files are run dir files the tool writes, which the agent may not edit.
	Files []string `json:"files,omitempty"`
}

// ToolMount is connection Conn's tools a run gets, from its tools built at Key.
// An empty Key is the connection's current one, which the launcher pins.
type ToolMount struct {
	Conn  string
	Key   string
	Tools []RunTool
}

// ErrNotReady is a launch that cannot happen yet, such as one whose tools are
// not built: the run stays queued, and is not counted as a failed launch.
var ErrNotReady = errors.New("not ready yet")
