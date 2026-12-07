package runner

import (
	"os"
	"path/filepath"

	"github.com/jgchn/jingles/adapterkit/podkit"
)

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
	sha, err := podkit.RunGit("", "--git-dir", w.Mirror, "rev-parse", "--verify", w.Ref+"^{commit}")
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
	// and a sandbox can mount it alone. Origin stays the source (an adapter's
	// git tool may check it). No symlinks: they become plain files, so the agent's Read of the
	// worktree never follows one out of it.
	if _, err := podkit.RunGit("", "clone", "-q", "-c", "core.symlinks=false", "--no-checkout", w.Mirror, w.Dir); err != nil {
		return "", err
	}
	if _, err := podkit.RunGit(w.Dir, "checkout", "-q", "--detach", sha); err != nil {
		return "", err
	}
	if identityName != "" {
		if _, err := podkit.RunGit(w.Dir, "config", "user.name", identityName); err != nil {
			return "", err
		}
		if _, err := podkit.RunGit(w.Dir, "config", "user.email", identityEmail); err != nil {
			return "", err
		}
	}
	return sha, nil
}

// descends reports whether commit is in the mirror and descends from ancestor.
func (w Worktree) descends(commit, ancestor string) bool {
	_, err := podkit.RunGit("", "--git-dir", w.Mirror, "merge-base", "--is-ancestor", ancestor, commit)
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
