package podkit

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RunGit runs git with hooks off and no global config and returns its trimmed
// stdout. dir is the working directory, or "" for args that name the repo.
func RunGit(dir string, args ...string) (string, error) {
	argv := append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
	cmd := exec.Command("git", argv...)
	cmd.Dir = dir
	env := dir
	if env == "" {
		env = os.TempDir()
	}
	cmd.Env = GitEnv(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// GitEnv is the caller's env without any GIT_ variable, plus settings that keep
// git from reading global config, prompting, paging, or fetching.
func GitEnv(worktree string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(worktree), // never use a parent repo
		"GIT_PAGER=cat",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_MERGE_AUTOEDIT=no",
	)
}
