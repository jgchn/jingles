package runner

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
)

// runGit runs git with hooks off and no global config and returns its trimmed
// stdout. dir is the working directory, or "" for args that name the repo.
func runGit(dir string, args ...string) (string, error) {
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

// Worktree says where a run's code comes from and goes.
type Worktree struct {
	Mirror string // read-only; never written
	Dir    string
	Kind   core.SubjectKind
	Number int
	// Requested is the run's head. A PR is checked out at it when it descends
	// from refs/pull/<n>/head: GitHub moves that ref a moment after a push, so a
	// review started right after the fixer's push would get the commit before it.
	Requested string
}

// Prepare clones the mirror into Dir afresh and checks out the subject's head:
// the PR head, or the default branch's tip (the mirror's HEAD) for an issue. It
// returns the commit checked out. A write checkout also gets the commit identity.
func (w Worktree) Prepare(identityName, identityEmail string) (string, error) {
	var ref string
	switch w.Kind {
	case core.KindPR:
		ref = "refs/pull/" + strconv.Itoa(w.Number) + "/head"
	case core.KindIssue:
		ref = "HEAD"
	default:
		return "", fmt.Errorf("no checkout for subject kind %q", w.Kind)
	}
	sha, err := runGit("", "--git-dir", w.Mirror, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	if w.Kind == core.KindPR && w.Requested != "" && w.Requested != sha && w.descends(w.Requested, sha) {
		sha = w.Requested
	}
	if err := clearDir(w.Dir); err != nil {
		return "", err
	}
	// A standalone clone rather than git worktree, so .git is inside the worktree
	// and a sandbox can mount it alone. Origin stays the mirror (jingles-git checks
	// it). No symlinks: they become plain files, so the agent's Read of the
	// worktree never follows one out of it.
	if _, err := runGit("", "clone", "-q", "-c", "core.symlinks=false", "--no-checkout", w.Mirror, w.Dir); err != nil {
		return "", err
	}
	if _, err := runGit(w.Dir, "checkout", "-q", "--detach", sha); err != nil {
		return "", err
	}
	if identityName != "" {
		if _, err := runGit(w.Dir, "config", "user.name", identityName); err != nil {
			return "", err
		}
		if _, err := runGit(w.Dir, "config", "user.email", identityEmail); err != nil {
			return "", err
		}
	}
	return sha, nil
}

// descends reports whether commit is in the mirror and descends from ancestor.
func (w Worktree) descends(commit, ancestor string) bool {
	_, err := runGit("", "--git-dir", w.Mirror, "merge-base", "--is-ancestor", ancestor, commit)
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
