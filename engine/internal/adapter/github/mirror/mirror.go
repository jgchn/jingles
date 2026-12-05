// Package mirror keeps a bare mirror of each watched repo on the PVC. The
// controller clones or fetches it with the write token before a run starts; agent
// and script pods mount it read-only and never fetch from GitHub themselves.
package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// GitTimeout bounds one git command.
const GitTimeout = 10 * time.Minute

// lowMemoryGit keeps fetches inside the controller's memory limit. A repo of large
// delta-compressed files made index-pack's default threads and delta cache use more
// than 1 GiB, so the controller was OOM-killed mid-fetch and retried on every start.
var lowMemoryGit = []string{
	"-c", "pack.threads=1",
	"-c", "core.deltaBaseCacheLimit=32m",
	"-c", "core.bigFileThreshold=16m",
	"-c", "core.packedGitLimit=256m",
	"-c", "core.packedGitWindowSize=32m",
}

// gitMemoryKiB caps git's address space under the controller's 2Gi limit, so a
// repo that still needs more fails the fetch instead of the kernel killing the
// controller. The cap is best effort: where ulimit -v is unsupported (macOS) git
// runs without it.
const gitMemoryKiB = 1200 * 1024

var cappedGit = []string{"sh", "-c", `ulimit -v "$0" 2>/dev/null; exec "$@"`, strconv.Itoa(gitMemoryKiB)}

// gitAuthEnv lets git authenticate to GitHub with $GH_TOKEN without writing
// credentials to disk. The helper is a shell function: gh's Go runtime cannot start
// under the ulimit -v cap on a many-core node.
var gitAuthEnv = []string{
	"GIT_CONFIG_COUNT=1",
	"GIT_CONFIG_KEY_0=credential.https://github.com.helper",
	`GIT_CONFIG_VALUE_0=!f() { echo username=x-access-token; echo "password=$GH_TOKEN"; }; f`,
	"GIT_TERMINAL_PROMPT=0",
}

// syncRefspecs are what Sync fetches and prunes: GitHub's own namespaces. A
// mirror clone's default refspec is refs/*, whose prune would delete the push
// built-in's temporary refs (refs/jingles/*) while a push is using them.
var syncRefspecs = []string{"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*", "+refs/pull/*:refs/pull/*"}

// GitHubURL is where mirrors are cloned from.
const GitHubURL = "https://github.com"

// Dir is repo's mirror under the PVC's data dir.
func Dir(dataDir, repo string) string {
	return filepath.Join(dataDir, "mirrors", repo+".git")
}

// Mirrors syncs the mirrors under DataDir.
type Mirrors struct {
	DataDir string
	// Remote is the base URL repos are cloned from; "" means GitHubURL. Tests use a
	// local directory.
	Remote string
}

// Dir is repo's mirror.
func (m *Mirrors) Dir(repo string) string { return Dir(m.DataDir, repo) }

// Sync clones repo's mirror on first use, else fetches it, with token (the write
// token; reads of private repos need it).
func (m *Mirrors) Sync(ctx context.Context, repo, token string) error {
	if err := checkRepo(repo); err != nil {
		return err
	}
	dir := m.Dir(repo)
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		args := append([]string{"fetch", "--prune", "origin"}, syncRefspecs...)
		_, err := Git(ctx, dir, token, args...)
		return err
	}
	// First use, or a clone that died partway.
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	_, err := Git(ctx, "", token, "clone", "--mirror", m.url(repo), dir)
	return err
}

// FetchPRHead fetches refs/pull/<number>/head into repo's mirror, which must exist,
// and returns the commit it points at. Sync fetches every ref; this is the cheap
// refresh for one PR, say right before a push.
func (m *Mirrors) FetchPRHead(ctx context.Context, repo string, number int, token string) (string, error) {
	if err := checkRepo(repo); err != nil {
		return "", err
	}
	if number <= 0 {
		return "", fmt.Errorf("PR number %d", number)
	}
	dir := m.Dir(repo)
	ref := fmt.Sprintf("refs/pull/%d/head", number)
	if _, err := Git(ctx, dir, token, "fetch", "origin", "+"+ref+":"+ref); err != nil {
		return "", err
	}
	return Git(ctx, dir, "", "rev-parse", "--verify", ref+"^{commit}")
}

func (m *Mirrors) url(repo string) string {
	base := m.Remote
	if base == "" {
		base = GitHubURL
	}
	return strings.TrimSuffix(base, "/") + "/" + repo + ".git"
}

// checkRepo refuses names that would put a mirror outside mirrors/.
func checkRepo(repo string) error {
	owner, name, _ := strings.Cut(repo, "/")
	if !core.ValidRepo(repo) || owner == "." || owner == ".." || name == "." || name == ".." ||
		strings.HasPrefix(owner, "-") {
		return fmt.Errorf("repo %q: want owner/name", repo)
	}
	return nil
}

// Git runs git in dir ("" for none) with the low-memory settings, under the
// memory cap, with hooks off, and returns its trimmed stdout. With a token, git
// authenticates to github.com with it. Push and other mirror users go through
// here too, so every git the controller runs is capped.
func Git(ctx context.Context, dir, token string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, GitTimeout)
	defer cancel()
	cmd := gitCommand(ctx, dir, token, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func gitCommand(ctx context.Context, dir, token string, args ...string) *exec.Cmd {
	argv := append([]string{}, cappedGit...)
	argv = append(argv, "git")
	if dir != "" {
		argv = append(argv, "-C", dir)
	}
	argv = append(argv, "-c", "core.hooksPath=/dev/null")
	argv = append(argv, lowMemoryGit...)
	argv = append(argv, args...)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), gitAuthEnv...)
	if token != "" {
		cmd.Env = append(cmd.Env, "GH_TOKEN="+token)
	}
	return cmd
}
