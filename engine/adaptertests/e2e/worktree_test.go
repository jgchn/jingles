package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jgchn/jingles/adapters/github/runpod"
	"github.com/jgchn/jingles/engine/internal/runner"
)

// jingles-git accepts the config the runner's Worktree.Prepare writes,
// identity included.
func TestPreparedWorktreeConfigIsSafe(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir()) // macOS temp dirs sit behind a symlink
	if err != nil {
		t.Fatal(err)
	}
	src, mirror := filepath.Join(root, "src"), filepath.Join(root, "mirror.git")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(root, "init", "-q", "-b", "main", src)
	if err := os.WriteFile(filepath.Join(src, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(src, "add", ".")
	git(src, "commit", "-qm", "init")
	git(src, "update-ref", "refs/pull/7/head", "HEAD")
	git(root, "clone", "-q", "--mirror", src, mirror)
	w := runner.Worktree{Mirror: mirror, Dir: filepath.Join(root, "wt"), Ref: "refs/pull/7/head"}
	if _, err := w.Prepare("jgchn", "jgchn@users.noreply.github.com"); err != nil {
		t.Fatal(err)
	}
	if problems, err := runpod.UnsafeGitConfig(w.Dir, mirror); err != nil || len(problems) > 0 {
		t.Errorf("a prepared worktree's config is unsafe: %v %v", problems, err)
	}
}
