package mirror

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var ctx = context.Background()

const repo = "inference-sim/inference-sim"

// run runs a plain git command for test setup, away from the user's git config.
func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// upstream makes a local stand-in for GitHub: <root>/<repo>.git with a main
// branch and a PR head ref.
func upstream(t *testing.T) (root, prHead string) {
	t.Helper()
	root = t.TempDir()
	work := filepath.Join(root, "work")
	run(t, root, "init", "-q", "-b", "main", work)
	run(t, work, "commit", "-q", "--allow-empty", "-m", "one")
	prHead = run(t, work, "rev-parse", "HEAD")
	bare := filepath.Join(root, repo+".git")
	run(t, root, "clone", "-q", "--bare", work, bare)
	run(t, bare, "update-ref", "refs/pull/7/head", prHead)
	return root, prHead
}

func TestSyncClonesThenFetches(t *testing.T) {
	root, prHead := upstream(t)
	m := &Mirrors{DataDir: t.TempDir(), Remote: root}
	dir := m.Dir(repo)
	if dir != filepath.Join(m.DataDir, "mirrors", repo+".git") {
		t.Errorf("Dir = %s", dir)
	}
	// A clone that died partway is removed before cloning again.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "junk"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx, repo, "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "junk")); !os.IsNotExist(err) {
		t.Error("the partial clone was kept")
	}
	if got := run(t, dir, "rev-parse", "refs/pull/7/head"); got != prHead {
		t.Errorf("mirrored PR head = %s, want %s", got, prHead)
	}

	// A new PR head upstream arrives with the next sync (a fetch, not a clone).
	bare := filepath.Join(root, repo+".git")
	run(t, bare, "update-ref", "refs/pull/8/head", prHead)
	if err := m.Sync(ctx, repo, "tok"); err != nil {
		t.Fatal(err)
	}
	if got := run(t, dir, "rev-parse", "refs/pull/8/head"); got != prHead {
		t.Errorf("after fetch: %s", got)
	}
}

func TestFetchPRHead(t *testing.T) {
	root, prHead := upstream(t)
	m := &Mirrors{DataDir: t.TempDir(), Remote: root}
	if err := m.Sync(ctx, repo, ""); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	run(t, work, "commit", "-q", "--allow-empty", "-m", "two")
	next := run(t, work, "rev-parse", "HEAD")
	run(t, work, "push", "-q", filepath.Join(root, repo+".git"), "HEAD:refs/pull/7/head")
	if next == prHead {
		t.Fatal("setup")
	}
	got, err := m.FetchPRHead(ctx, repo, 7, "")
	if err != nil || got != next {
		t.Errorf("FetchPRHead = %q, %v; want %s", got, err, next)
	}
	if _, err := m.FetchPRHead(ctx, repo, 99, ""); err == nil {
		t.Error("a missing PR head should fail")
	}
}

func TestRepoNamesStayUnderMirrors(t *testing.T) {
	m := &Mirrors{DataDir: t.TempDir()}
	for _, bad := range []string{"", "o", "../x", "o/..", "./x", "o/r/x", "-o/r"} {
		if err := m.Sync(ctx, bad, ""); err == nil {
			t.Errorf("Sync(%q) accepted", bad)
		}
		if _, err := m.FetchPRHead(ctx, bad, 1, ""); err == nil {
			t.Errorf("FetchPRHead(%q) accepted", bad)
		}
	}
}

func TestGitRunsWithLowMemorySettingsUnderACap(t *testing.T) {
	cmd := gitCommand(ctx, "/m", "tok", "fetch", "--prune", "origin")
	args := cmd.Args
	if !slices.Equal(args[:4], cappedGit) || args[4] != "git" {
		t.Errorf("args = %v", args)
	}
	for _, s := range []string{"pack.threads=1", "core.deltaBaseCacheLimit=32m", "core.packedGitLimit=256m", "core.hooksPath=/dev/null"} {
		if !slices.Contains(args, s) {
			t.Errorf("missing %s in %v", s, args)
		}
	}
	if !slices.Equal(args[len(args)-3:], []string{"fetch", "--prune", "origin"}) || !slices.Contains(args, "/m") {
		t.Errorf("args = %v", args)
	}
	if !slices.Contains(cmd.Env, "GH_TOKEN=tok") {
		t.Error("token not in git's env")
	}
	if cmd := gitCommand(ctx, "", "", "status"); slices.ContainsFunc(cmd.Env, func(e string) bool { return e == "GH_TOKEN=" }) {
		t.Error("empty token set")
	}
}

func TestCapWrapperPassesArgumentsThrough(t *testing.T) {
	out, err := exec.Command(cappedGit[0], append(cappedGit[1:], "echo", "a b", "c")...).Output()
	if err != nil || string(out) != "a b c\n" {
		t.Errorf("out = %q, %v", out, err)
	}
}

func TestCapTurnsARunawayChildIntoAFailure(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("ulimit -v is enforced on Linux only")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("needs python3 to allocate")
	}
	// A 2 GiB allocation under a 1.2 GiB cap fails instead of growing the controller.
	if exec.Command(cappedGit[0], append(cappedGit[1:], python, "-c", "x = bytearray(2 << 30)")...).Run() == nil {
		t.Error("the capped child succeeded")
	}
}

// The credential helper runs inside the cap; gh's Go runtime could not start there.
func TestGitGetsTheTokenUnderTheCap(t *testing.T) {
	cmd := gitCommand(ctx, "", "tok", "credential", "fill")
	cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	cmd.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	out, err := cmd.Output()
	if err != nil || !strings.Contains(string(out), "username=x-access-token\npassword=tok\n") {
		t.Errorf("credential fill = %q, %v", out, err)
	}
}

func TestSyncKeepsJinglesRefs(t *testing.T) {
	root, prHead := upstream(t)
	m := &Mirrors{DataDir: t.TempDir(), Remote: root}
	if err := m.Sync(ctx, repo, "tok"); err != nil {
		t.Fatal(err)
	}
	dir := m.Dir(repo)
	bare := filepath.Join(root, repo+".git")
	run(t, bare, "update-ref", "refs/heads/gone", prHead)
	if err := m.Sync(ctx, repo, "tok"); err != nil {
		t.Fatal(err)
	}
	// The push built-in's temporary ref survives a sync; a branch deleted
	// upstream is still pruned.
	run(t, dir, "update-ref", "refs/jingles/push/1", prHead)
	run(t, bare, "update-ref", "-d", "refs/heads/gone")
	if err := m.Sync(ctx, repo, "tok"); err != nil {
		t.Fatal(err)
	}
	refs := run(t, dir, "for-each-ref", "--format=%(refname)")
	if !strings.Contains(refs, "refs/jingles/push/1") || strings.Contains(refs, "refs/heads/gone") {
		t.Errorf("refs after sync:\n%s", refs)
	}
}
