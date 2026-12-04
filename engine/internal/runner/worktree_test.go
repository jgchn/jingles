package runner

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// snapshot records every path and mtime under root.
func snapshot(t *testing.T, root string) map[string]time.Time {
	t.Helper()
	out := map[string]time.Time{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out[p] = info.ModTime()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func chmodTree(t *testing.T, root string, write bool) {
	t.Helper()
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		info, _ := d.Info()
		mode := info.Mode().Perm() &^ 0o222
		if write {
			mode |= 0o200
		}
		return os.Chmod(p, mode)
	})
}

func TestPrepareClonesFromAReadOnlyMirror(t *testing.T) {
	m := newTestMirror(t)
	chmodTree(t, m.mirror, false) // as mounted in the agent pod
	t.Cleanup(func() { chmodTree(t, m.mirror, true) })
	before := snapshot(t, m.mirror)

	wt, sha := m.worktree(t, false)
	if sha != m.head || gitT(t, wt, "rev-parse", "HEAD") != m.head {
		t.Fatalf("checked out %s, want %s", sha, m.head)
	}
	if fi, err := os.Stat(filepath.Join(wt, ".git")); err != nil || !fi.IsDir() {
		t.Fatal("want a standalone clone with .git inside the worktree")
	}
	if got := gitT(t, wt, "remote", "get-url", "origin"); got != m.mirror {
		t.Errorf("origin = %s, want the mirror", got)
	}
	// What sandboxed code could do; the next run starts over.
	writeFile(t, filepath.Join(wt, "junk"), "x")
	gitT(t, wt, "config", "core.fsmonitor", "evil")
	if _, sha2 := m.worktree(t, false); sha2 != m.head {
		t.Fatal("second prepare moved")
	}
	if _, err := os.Stat(filepath.Join(wt, "junk")); err == nil {
		t.Error("junk survived")
	}
	if b, _ := os.ReadFile(filepath.Join(wt, ".git", "config")); strings.Contains(string(b), "fsmonitor") {
		t.Error("planted config survived")
	}
	after := snapshot(t, m.mirror)
	if len(after) != len(before) {
		t.Errorf("mirror changed: %d paths, then %d", len(before), len(after))
	}
	for p, mt := range before {
		if !after[p].Equal(mt) {
			t.Errorf("mirror path %s changed", p)
		}
	}
}

func TestPrepareTakesARequestedHeadGitHubHasNotCaughtUpWith(t *testing.T) {
	m := newTestMirror(t)
	tree := gitT(t, "", "--git-dir", m.mirror, "rev-parse", m.head+"^{tree}")
	pushed := gitT(t, "", "--git-dir", m.mirror, "commit-tree", "-p", m.head, "-m", "fix", tree)
	other := gitT(t, "", "--git-dir", m.mirror, "commit-tree", "-m", "unrelated", tree)
	prepare := func(requested string) string {
		w := Worktree{Mirror: m.mirror, Dir: WorktreeDir(m.data, testRepo, 7), Kind: core.KindPR, Number: 7, Requested: requested}
		sha, err := w.Prepare("", "")
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	if got := prepare(pushed); got != pushed {
		t.Errorf("right after a push: got %s, want the pushed %s", got, pushed)
	}
	// A head that moved on past the request, or one not descended from refs/pull, loses.
	gitT(t, "", "--git-dir", m.mirror, "update-ref", "refs/pull/7/head", pushed)
	for _, req := range []string{m.head, other, "ffffffffffffffffffffffffffffffffffffffff"} {
		if got := prepare(req); got != pushed {
			t.Errorf("requested %s: got %s, want %s", req, got, pushed)
		}
	}
}

func TestWorktreeSymlinksArePlainFiles(t *testing.T) {
	m := newTestMirror(t)
	if err := os.Symlink("/etc/hostname", filepath.Join(m.src, "link")); err != nil {
		t.Fatal(err)
	}
	gitT(t, m.src, "add", ".")
	gitT(t, m.src, "commit", "-qm", "link")
	gitT(t, m.src, "update-ref", "refs/pull/7/head", "HEAD")
	gitT(t, "", "--git-dir", m.mirror, "fetch", "-q", m.src, "+refs/*:refs/*")
	wt, _ := m.worktree(t, false)
	fi, err := os.Lstat(filepath.Join(wt, "link"))
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("link is a symlink or missing: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "link")); string(b) != "/etc/hostname" {
		t.Errorf("link = %q", b)
	}
}

func TestIssueRunsCheckOutTheDefaultBranchTip(t *testing.T) {
	m := newTestMirror(t)
	writeFile(t, filepath.Join(m.src, "b.go"), "package a\n")
	gitT(t, m.src, "add", ".")
	gitT(t, m.src, "commit", "-qm", "main moves on")
	gitT(t, "", "--git-dir", m.mirror, "fetch", "-q", m.src, "+refs/heads/*:refs/heads/*")
	tip := gitT(t, m.src, "rev-parse", "HEAD")
	w := Worktree{Mirror: m.mirror, Dir: WorktreeDir(m.data, testRepo, 2819), Kind: core.KindIssue, Number: 2819}
	sha, err := w.Prepare("", "")
	if err != nil || sha != tip || gitT(t, w.Dir, "rev-parse", "HEAD") != tip {
		t.Fatalf("issue checkout = %s, %v; want the default branch tip %s", sha, err, tip)
	}
}

func TestWriteCheckoutGetsTheCommitIdentity(t *testing.T) {
	m := newTestMirror(t)
	wt, _ := m.worktree(t, true)
	if got := gitT(t, wt, "config", "--local", "user.name") + " " + gitT(t, wt, "config", "--local", "user.email"); got != "jgchn jgchn@users.noreply.github.com" {
		t.Errorf("identity = %q", got)
	}
	if problems, err := UnsafeGitConfig(wt, m.mirror); err != nil || len(problems) > 0 {
		t.Errorf("a prepared worktree's config is unsafe: %v %v", problems, err)
	}
}
