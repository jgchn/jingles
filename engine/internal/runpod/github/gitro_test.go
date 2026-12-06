package github

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
	"github.com/jgchn/jingles/engine/internal/runner"
)

// gitRepo is a prepared PR worktree with jingles-git's env set. write makes it a
// write checkout, with the commit identity.
func gitRepo(t *testing.T, write bool) (wt string, m testMirror) {
	t.Helper()
	m = newTestMirror(t)
	wt, _ = m.worktree(t, write)
	t.Setenv(core.EnvWorktree, wt)
	t.Setenv(core.EnvCheckoutSource, m.mirror)
	checkout := core.CheckoutRead
	if write {
		checkout = core.CheckoutWrite
	}
	t.Setenv(core.EnvCheckout, string(checkout))
	return wt, m
}

func runGitMain(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := GitMain(args, &out, &errb)
	return code, out.String(), errb.String()
}

// plant writes an executable script that records that it ran.
func plant(t *testing.T, path, marker string) string {
	t.Helper()
	writeFile(t, path, "#!/bin/sh\ntouch "+marker+"\nexit 1\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// dirtyStat makes the index stale, so status rewrites it (and fires post-index-change).
func dirtyStat(t *testing.T, wt string) {
	t.Helper()
	if err := os.Chtimes(filepath.Join(wt, "a.go"), time.Unix(0, 0), time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
}

func TestGitPlantedHookDoesNotRun(t *testing.T) {
	wt, _ := gitRepo(t, false)
	marker := filepath.Join(t.TempDir(), "RAN")
	plant(t, filepath.Join(wt, ".git", "hooks", "post-index-change"), marker)
	dirtyStat(t, wt)
	gitT(t, wt, "status")
	if !exists(marker) {
		t.Fatal("control: plain git should run the hook")
	}
	os.Remove(marker)
	dirtyStat(t, wt)
	if code, _, errs := runGitMain("status"); code != 0 {
		t.Fatalf("status = %d: %s", code, errs)
	}
	if exists(marker) {
		t.Error("jingles-git ran a planted hook")
	}
}

func TestGitNestedRepoConfigDoesNotRun(t *testing.T) {
	wt, _ := gitRepo(t, false)
	marker := filepath.Join(t.TempDir(), "RAN")
	sub := filepath.Join(filepath.Dir(wt), "sub")
	gitT(t, filepath.Dir(wt), "init", "-q", sub)
	writeFile(t, filepath.Join(sub, "s"), "s\n")
	gitT(t, sub, "add", ".")
	gitT(t, sub, "commit", "-qm", "sub")
	head := gitT(t, sub, "rev-parse", "HEAD")
	gitT(t, wt, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
	if err := os.Rename(sub, filepath.Join(wt, "sub")); err != nil {
		t.Fatal(err)
	}
	gitT(t, wt, "commit", "-qm", "gitlink")
	gitT(t, filepath.Join(wt, "sub"), "config", "core.fsmonitor", plant(t, filepath.Join(t.TempDir(), "fsm"), marker))
	gitT(t, wt, "status")
	if !exists(marker) {
		t.Fatal("control: plain git status should recurse into the nested repo")
	}
	os.Remove(marker)
	for _, args := range [][]string{{"status"}, {"diff", "HEAD"}} {
		if code, _, errs := runGitMain(args...); code != 0 {
			t.Fatalf("%v = %d: %s", args, code, errs)
		}
	}
	if exists(marker) {
		t.Error("jingles-git ran the nested repo's fsmonitor")
	}
}

func TestGitRefusesUnsafeRepoConfig(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"filter.x.clean", "touch {m}"},
		{"diff.x.textconv", "touch {m}"},
		{"core.pager", "touch {m}"},
		{"core.fsmonitor", "{m}"},
		{"include.path", "/elsewhere"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			wt, _ := gitRepo(t, false)
			marker := filepath.Join(t.TempDir(), "RAN")
			writeFile(t, filepath.Join(wt, ".gitattributes"), "* filter=x diff=x\n")
			gitT(t, wt, "config", tc.key, strings.ReplaceAll(tc.value, "{m}", marker))
			dirtyStat(t, wt)
			if code, _, _ := runGitMain("diff"); code != podkit.ExitUsage {
				t.Errorf("diff = %d, want %d", code, podkit.ExitUsage)
			}
			if exists(marker) {
				t.Error("a configured program ran")
			}
		})
	}
}

func TestGitRefusesConfigPrepareDoesNotWrite(t *testing.T) {
	for _, args := range [][]string{
		{"remote.origin.promisor", "true"},
		{"remote.origin.partialclonefilter", "blob:none"},
		{"remote.origin.uploadpack", "x"},
		{"--add", "remote.origin.fetch", "+refs/pull/*:refs/pull/*"},
		{"remote.origin.url", "https://github.com/x/y.git"},
		{"remote.other.url", "/elsewhere"},
		{"url./elsewhere.insteadOf", "/"},
		{"includeIf.gitdir:/.path", "/elsewhere"},
		{"branch.main.merge", "refs/heads/other"},
		{"branch.main.remote", "other"},
		{"core.symlinks", "true"},
		{"core.sshCommand", "x"},
		{"extensions.partialclone", "origin"},
		{"--unset", "remote.origin.url"},
		{"--add", "user.name", "second"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			wt, _ := gitRepo(t, true)
			gitT(t, wt, append([]string{"config"}, args...)...)
			if code, out, _ := runGitMain("log", "-1"); code != podkit.ExitUsage || out != "" {
				t.Errorf("log = %d %q, want %d and no output", code, out, podkit.ExitUsage)
			}
		})
	}
}

func TestGitRefusesWithoutItsEnv(t *testing.T) {
	for _, unset := range []string{core.EnvWorktree, core.EnvCheckoutSource} {
		gitRepo(t, false)
		t.Setenv(unset, "")
		if code, _, _ := runGitMain("log", "-1"); code != podkit.ExitUsage {
			t.Errorf("without $%s: %d", unset, code)
		}
	}
	// A mirror other than the worktree's origin is a config mismatch.
	gitRepo(t, false)
	t.Setenv(core.EnvCheckoutSource, "/elsewhere")
	if code, _, _ := runGitMain("log", "-1"); code != podkit.ExitUsage {
		t.Errorf("with another mirror: %d", code)
	}
}

func TestGitNeverFetches(t *testing.T) {
	argv := GitArgv("log", nil, false)
	if i := slices.Index(argv, "protocol.allow=never"); i < 1 || argv[i-1] != "-c" {
		t.Errorf("argv = %v", argv)
	}
	if !slices.Contains(runner.GitEnv("/wt"), "GIT_NO_LAZY_FETCH=1") {
		t.Error("lazy fetch is on")
	}
}

func TestGitRunsReadOnlySubcommands(t *testing.T) {
	wt, m := gitRepo(t, false)
	writeFile(t, filepath.Join(wt, "a.go"), "package b\n")
	var all string
	for _, args := range [][]string{{"diff", "--stat"}, {"log", "--oneline", "-1"}, {"blame", "-L", "1,1", "a.go"}, {"rev-parse", "HEAD"}} {
		code, out, errs := runGitMain(args...)
		if code != 0 {
			t.Fatalf("%v = %d: %s", args, code, errs)
		}
		all += out
	}
	for _, want := range []string{"a.go", "init", m.head} {
		if !strings.Contains(all, want) {
			t.Errorf("output lacks %q:\n%s", want, all)
		}
	}
}

func TestGitIgnoresCallerGitEnv(t *testing.T) {
	wt, _ := gitRepo(t, false)
	other := filepath.Join(t.TempDir(), "other")
	gitT(t, filepath.Dir(other), "init", "-q", other)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.hookspath'='/x'")
	code, out, errs := runGitMain("rev-parse", "--show-toplevel")
	if code != 0 || strings.TrimSpace(out) != wt {
		t.Errorf("rev-parse = %d %q %s, want %s", code, out, errs, wt)
	}
}

func TestGitArgvPrependsSafeOptions(t *testing.T) {
	argv := GitArgv("diff", []string{"HEAD"}, false)
	if argv[0] != "git" || argv[1] != "--no-pager" {
		t.Errorf("argv = %v", argv)
	}
	for _, pair := range []string{"core.hooksPath=/dev/null", "diff.external=", "core.fsmonitor=false"} {
		if i := slices.Index(argv, pair); i < 1 || argv[i-1] != "-c" {
			t.Errorf("%s missing from %v", pair, argv)
		}
	}
	if tail := argv[slices.Index(argv, "diff"):]; !slices.Equal(tail, []string{"diff", "--no-ext-diff", "--no-textconv", "HEAD"}) {
		t.Errorf("tail = %v", tail)
	}
	if slices.Contains(GitArgv("blame", []string{"a.go"}, false), "--no-ext-diff") {
		t.Error("blame got diff flags")
	}
}

var forbiddenGitArgs = []string{
	"-c", "-ccore.pager=x", "--output=/tmp/x", "--output", "--outp=/tmp/x", "-o", "-pc", "-po",
	"--ext-diff", "--ext", "--textconv", "--upload-pack=x", "--exec=x", "--git-dir=/x",
	"--work-tree=/x", "--config-env=core.pager=X", "--no-index", "--contents=/proc/self/environ",
	"--ignore-revs-file=/etc/passwd", "-O/etc/passwd", "--orderfile=/etc/passwd",
	"--submodule=diff", "--ignore-submodules=none",
}

func TestGitRejectsForbiddenOptionsInEveryPosition(t *testing.T) {
	// No env at all: a rejected option must fail before git could run.
	t.Setenv(core.EnvWorktree, "")
	t.Setenv(core.EnvCheckout, string(core.CheckoutWrite))
	for _, sub := range append(slices.Clone(GitReadSubcommands), GitWriteSubcommands...) {
		for _, bad := range forbiddenGitArgs {
			for _, args := range [][]string{{bad}, {bad, "HEAD"}, {"HEAD", bad}, {"HEAD", "--", bad}, {"-p", bad, "a.go"}} {
				code, _, errs := runGitMain(append([]string{sub}, args...)...)
				if code != podkit.ExitUsage || !strings.Contains(errs, "not allowed") {
					t.Errorf("%s %v = %d %q", sub, args, code, errs)
				}
			}
		}
	}
}

func TestGitRejectsOtherSubcommands(t *testing.T) {
	for _, argv := range [][]string{{}, {"push"}, {"fetch"}, {"config", "core.pager"}, {"-c", "x=y", "log"}, {"--git-dir=/x"}} {
		if code, _, errs := runGitMain(argv...); code != podkit.ExitUsage || !strings.Contains(errs, "usage") {
			t.Errorf("%v = %d", argv, code)
		}
	}
}

func TestGitBlameRevsFileRejected(t *testing.T) {
	if bad := GitRejected("blame", []string{"-S", "/etc/passwd", "a.go"}); bad != "-S" {
		t.Errorf("blame -S: %q", bad)
	}
	if bad := GitRejected("log", []string{"-S", "needle"}); bad != "" {
		t.Errorf("pickaxe rejected: %q", bad)
	}
}

func TestGitWritesNeedAWriteCheckout(t *testing.T) {
	for _, checkout := range []string{string(core.CheckoutRead), string(core.CheckoutNone), ""} {
		wt, _ := gitRepo(t, false)
		t.Setenv(core.EnvCheckout, checkout)
		writeFile(t, filepath.Join(wt, "a.go"), "package a // x\n")
		for _, args := range [][]string{{"add", "a.go"}, {"commit", "-am", "x"}} {
			if code, _, _ := runGitMain(args...); code != podkit.ExitUsage {
				t.Errorf("checkout %q: %v = %d", checkout, args, code)
			}
		}
		if got := gitT(t, wt, "status", "--porcelain"); got != "M a.go" {
			t.Errorf("status = %q", got)
		}
	}
}

func TestGitCommitsAsTheConfiguredIdentity(t *testing.T) {
	wt, _ := gitRepo(t, true)
	marker := filepath.Join(t.TempDir(), "RAN")
	plant(t, filepath.Join(wt, ".git", "hooks", "pre-commit"), marker)
	writeFile(t, filepath.Join(wt, "a.go"), "package a // fixed\n")
	for _, args := range [][]string{{"add", "a.go"}, {"commit", "-m", "Fix a"}} {
		if code, _, errs := runGitMain(args...); code != 0 {
			t.Fatalf("%v = %d: %s", args, code, errs)
		}
	}
	if exists(marker) {
		t.Error("the pre-commit hook ran")
	}
	// gitT's own -c identity would win over the repo's, so read the commit plainly.
	cmd := GitArgv("log", []string{"-1", "--format=%an <%ae>|%cn|%s"}, false)
	got, err := runner.RunGit(wt, cmd[1:]...)
	if want := "jgchn <jgchn@users.noreply.github.com>|jgchn|Fix a"; err != nil || got != want {
		t.Errorf("commit = %q %v, want %q", got, err, want)
	}
}

func TestGitMergesWithoutAnEditor(t *testing.T) {
	wt, _ := gitRepo(t, true)
	gitT(t, wt, "checkout", "-qb", "base")
	writeFile(t, filepath.Join(wt, "b.go"), "package b\n")
	gitT(t, wt, "add", ".")
	gitT(t, wt, "commit", "-qm", "base change")
	gitT(t, wt, "checkout", "-q", "-")
	writeFile(t, filepath.Join(wt, "c.go"), "package c\n")
	gitT(t, wt, "add", ".")
	gitT(t, wt, "commit", "-qm", "pr change")
	if code, _, errs := runGitMain("merge", "base"); code != 0 {
		t.Fatalf("merge = %d: %s", code, errs)
	}
	if parents := gitT(t, wt, "log", "-1", "--format=%p"); strings.Count(parents, " ") != 1 {
		t.Errorf("want a merge commit, parents %q", parents)
	}
}

func TestGitWriteOptionsThatReadFilesOrRunProgramsAreRefused(t *testing.T) {
	gitRepo(t, true)
	for _, argv := range [][]string{
		{"commit", "-F", "/proc/self/environ"},
		{"commit", "--file=/etc/passwd"},
		{"commit", "-t", "/etc/passwd"},
		{"commit", "--author=x <x@x>", "-m", "x"},
		{"commit", "-S", "-m", "x"},
		{"commit", "--gpg-sign", "-m", "x"},
		{"merge", "-s", "evil", "base"},
		{"merge", "--strategy=evil", "base"},
		{"merge", "-F", "/etc/passwd", "base"},
		{"add", "--pathspec-from-file=/etc/passwd"},
		{"rm", "--pathspec-from=/etc/passwd"},
	} {
		if code, _, _ := runGitMain(argv...); code != podkit.ExitUsage {
			t.Errorf("%v = %d", argv, code)
		}
	}
}

// jingles-git accepts the config runner.Worktree.Prepare writes, identity included.
func TestPreparedWorktreeConfigIsSafe(t *testing.T) {
	m := newTestMirror(t)
	wt, _ := m.worktree(t, true)
	if problems, err := UnsafeGitConfig(wt, m.mirror); err != nil || len(problems) > 0 {
		t.Errorf("a prepared worktree's config is unsafe: %v %v", problems, err)
	}
}
