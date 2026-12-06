package runner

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

// Worktree says where a run's code comes from and goes.
type Worktree struct {
	Mirror string // the checkout source, a read-only git repository; never written
	Dir    string
	Ref    string // the source's ref for the subject, as its connection names it
	// Requested is the run's version. The checkout is at it when it descends from
	// Ref: a source may move Ref a moment after a push, so a review started right
	// after the push would otherwise get the commit before it.
	Requested string
}

// Prepare clones the mirror into Dir afresh and checks out Ref (or Requested). It
// returns the commit checked out. A write checkout also gets the commit identity.
func (w Worktree) Prepare(identityName, identityEmail string) (string, error) {
	sha, err := RunGit("", "--git-dir", w.Mirror, "rev-parse", "--verify", w.Ref+"^{commit}")
	if err != nil {
		return "", err
	}
	if w.Requested != "" && w.Requested != sha && w.descends(w.Requested, sha) {
		sha = w.Requested
	}
	if err := clearDir(w.Dir); err != nil {
		return "", err
	}
	// A standalone clone rather than git worktree, so .git is inside the worktree
	// and a sandbox can mount it alone. Origin stays the mirror (jingles-git checks
	// it). No symlinks: they become plain files, so the agent's Read of the
	// worktree never follows one out of it.
	if _, err := RunGit("", "clone", "-q", "-c", "core.symlinks=false", "--no-checkout", w.Mirror, w.Dir); err != nil {
		return "", err
	}
	if _, err := RunGit(w.Dir, "checkout", "-q", "--detach", sha); err != nil {
		return "", err
	}
	if identityName != "" {
		if _, err := RunGit(w.Dir, "config", "user.name", identityName); err != nil {
			return "", err
		}
		if _, err := RunGit(w.Dir, "config", "user.email", identityEmail); err != nil {
			return "", err
		}
	}
	return sha, nil
}

// descends reports whether commit is in the mirror and descends from ancestor.
func (w Worktree) descends(commit, ancestor string) bool {
	_, err := RunGit("", "--git-dir", w.Mirror, "merge-base", "--is-ancestor", ancestor, commit)
	return err == nil
}

// clearDir empties dir, creating it if needed. Sandboxed code may have changed an
// old clone, .git included, so each run starts over; the directory itself stays,
// since it may be a mount point.
func clearDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}
