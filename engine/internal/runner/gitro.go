package runner

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
)

// jingles-git SUBCOMMAND [ARGS...]: the agent's only way to run git. Read-only
// subcommands in $JINGLES_WORKTREE, plus, with checkout: write, the local writes
// (stage, commit, merge the base branch, restore files). Nothing here talks to
// GitHub; jingles-push asks api-proxy to push. Every subcommand runs with hooks,
// external diff and textconv programs, fsmonitor, pagers, and submodule recursion
// off, and options that write or read files outside the repo are rejected. git
// refuses to run unless the worktree's config is what PrepareWorktree writes:
// filter drivers would run commands, and remote settings such as a promisor could
// make reads fetch.

var (
	GitReadSubcommands  = []string{"diff", "log", "show", "rev-parse", "blame", "status"}
	GitWriteSubcommands = []string{"add", "rm", "restore", "commit", "merge"}
)

var gitForbidden = []string{
	"-c", "--output", "-o", "--ext-diff", "--textconv", "--upload-pack", "--exec",
	"--git-dir", "--work-tree", "--config-env", "--no-index",
	// Read files outside the repo (blame --contents /proc/self/environ, for example).
	"--contents", "--ignore-revs-file", "--orderfile", "-O",
	// Recursing into a nested repo would use its own unchecked config.
	"--submodule", "--ignore-submodules",
}

// Options that read a file outside the repo (blame -S reads a revs file, commit -F
// and -t a message or template), run a program (-S/--gpg-sign runs gpg, merge -s a
// strategy binary), or set the author.
var gitForbiddenBySubcommand = map[string][]string{
	"blame":   {"-S"},
	"add":     {"--pathspec-from-file"},
	"rm":      {"--pathspec-from-file"},
	"restore": {"--pathspec-from-file"},
	"commit":  {"-F", "--file", "-t", "--template", "--author", "-S", "--gpg-sign", "--pathspec-from-file"},
	"merge":   {"-F", "--file", "-s", "--strategy", "-S", "--gpg-sign"},
}

// gitSafeConfig goes before every subcommand any helper runs.
var gitSafeConfig = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "diff.external=",
	"-c", "core.fsmonitor=false",
	"-c", "diff.ignoreSubmodules=all",
	"-c", "protocol.allow=never",
}

// The repo config PrepareWorktree's clone writes: these core keys with these
// values, origin pointing at the mirror, optional branch.<name> tracking, and the
// commit identity of a write checkout.
var (
	boolValues    = []string{"true", "false"}
	gitCoreConfig = map[string][]string{
		"core.repositoryformatversion": {"0"},
		"core.filemode":                boolValues,
		"core.bare":                    {"false"},
		"core.logallrefupdates":        {"true"},
		"core.ignorecase":              boolValues,
		"core.precomposeunicode":       boolValues,
		"core.symlinks":                {"false"},
	}
	gitBranchKey = regexp.MustCompile(`^branch\.(.+)\.(remote|merge)$`)
)

const gitDefaultFetch = "+refs/heads/*:refs/remotes/origin/*"

// GitRejected returns the first argument that is not allowed, or "".
func GitRejected(subcommand string, args []string) string {
	forbidden := append(slices.Clone(gitForbidden), gitForbiddenBySubcommand[subcommand]...)
	var long []string
	for _, f := range forbidden {
		if strings.HasPrefix(f, "--") {
			long = append(long, f[2:])
		}
	}
	for _, arg := range args {
		for _, f := range forbidden {
			if strings.HasPrefix(arg, f) {
				return arg
			}
		}
		if strings.HasPrefix(arg, "--") {
			// git accepts unambiguous abbreviations of long options (--outp for --output).
			name, _, _ := strings.Cut(arg[2:], "=")
			if name != "" && slices.ContainsFunc(long, func(n string) bool { return strings.HasPrefix(n, name) }) {
				return arg
			}
		} else if strings.HasPrefix(arg, "-") && strings.ContainsAny(arg[1:], "co") {
			// Bundled short flags (-pc, -po): refuse any with a forbidden letter.
			return arg
		}
	}
	return ""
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

// GitArgv is the full git command line for one subcommand. write adds what local
// writes need: no signing and no editor.
func GitArgv(subcommand string, args []string, write bool) []string {
	argv := append([]string{"git", "--no-pager"}, gitSafeConfig...)
	if write {
		argv = append(argv, "-c", "commit.gpgSign=false", "-c", "core.editor=true")
	}
	argv = append(argv, subcommand)
	if subcommand == "diff" || subcommand == "show" || subcommand == "log" {
		argv = append(argv, "--no-ext-diff", "--no-textconv")
	}
	return append(argv, args...)
}

// UnsafeGitConfig lists problems with the worktree's repo config (includes
// followed): keys or values PrepareWorktree does not write, repeated keys, or a
// missing origin.
func UnsafeGitConfig(worktree, mirror string) ([]string, error) {
	cmd := exec.Command("git", "config", "--list", "--includes", "--null")
	cmd.Dir, cmd.Env = worktree, GitEnv(worktree)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("cannot read repo config: %s", strings.TrimSpace(stderr.String()))
	}
	var keys, problems []string
	for _, entry := range strings.Split(string(out), "\x00") {
		if entry == "" {
			continue
		}
		key, value, _ := strings.Cut(entry, "\n")
		if !expectedGitConfig(key, value, mirror) || slices.Contains(keys, key) {
			problems = append(problems, key)
		}
		keys = append(keys, key)
	}
	for _, k := range []string{"remote.origin.url", "remote.origin.fetch"} {
		if !slices.Contains(keys, k) {
			problems = append(problems, "no "+k)
		}
	}
	return problems, nil
}

func expectedGitConfig(key, value, mirror string) bool {
	if allowed, ok := gitCoreConfig[key]; ok {
		return slices.Contains(allowed, value)
	}
	if m := gitBranchKey.FindStringSubmatch(key); m != nil {
		if m[2] == "remote" {
			return value == "origin"
		}
		return value == "refs/heads/"+m[1]
	}
	switch key {
	case "remote.origin.url":
		return value == mirror
	case "remote.origin.fetch":
		return value == gitDefaultFetch
	case "user.name", "user.email": // a write checkout's identity, set from config
		return true
	}
	return false
}

// checkWorktree is what every helper that runs git checks first.
func checkWorktree() (worktree, mirror string, err error) {
	vals, err := requireEnv(core.EnvWorktree, EnvMirror)
	if err != nil {
		return "", "", err
	}
	worktree, mirror = vals[0], vals[1]
	problems, err := UnsafeGitConfig(worktree, mirror)
	if err != nil {
		return "", "", err
	}
	if len(problems) > 0 {
		return "", "", fmt.Errorf("refusing, repo config sets %s", strings.Join(problems, ", "))
	}
	return worktree, mirror, nil
}

// GitMain is jingles-git; it returns the exit code.
func GitMain(args []string, stdout, stderr io.Writer) int {
	subcommands := append(slices.Clone(GitReadSubcommands), GitWriteSubcommands...)
	if len(args) == 0 || !slices.Contains(subcommands, args[0]) {
		fmt.Fprintf(stderr, "usage: jingles-git {%s} [ARGS...]\n", strings.Join(subcommands, ","))
		return ExitUsage
	}
	sub, rest := args[0], args[1:]
	if bad := GitRejected(sub, rest); bad != "" {
		fmt.Fprintf(stderr, "jingles-git: option not allowed: %s (pass values separately)\n", bad)
		return ExitUsage
	}
	write := slices.Contains(GitWriteSubcommands, sub)
	if write && os.Getenv(EnvCheckout) != string(core.CheckoutWrite) {
		fmt.Fprintf(stderr, "jingles-git: %s is only for agents with checkout: write\n", sub)
		return ExitUsage
	}
	worktree, _, err := checkWorktree()
	if err != nil {
		fmt.Fprintf(stderr, "jingles-git: %v\n", err)
		return ExitUsage
	}
	argv := GitArgv(sub, rest, write)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = worktree, GitEnv(worktree)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return exitCode(cmd.Run(), stderr, "jingles-git")
}

// exitCode turns a finished command's error into the exit code to pass on.
func exitCode(err error, stderr io.Writer, prog string) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() >= 0 {
		return ee.ExitCode()
	}
	fmt.Fprintf(stderr, "%s: %v\n", prog, err)
	return ExitFailed
}
