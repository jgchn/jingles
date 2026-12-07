package runpod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// jingles-push [--create BRANCH]: bundle the commits HEAD gained into BundleFile in
// the run dir and ask api-proxy for the built-in push. Without --create it
// fast-forwards the PR head; with it, it creates BRANCH from the default branch's
// tip it built on, sent as the base. The controller checks the bundle itself and never trusts what this says
// about it. Uncommitted changes are left behind.

// PushUsage is printed on any argument jingles-push does not accept.
const PushUsage = "usage: jingles-push [--create BRANCH]"

var branchRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)

// defaultTip is the default branch's tip in a worktree cloned from the mirror.
const defaultTip = "refs/remotes/origin/HEAD"

// Bundle writes the commits HEAD gained over base, minus any the mirror's
// branches already have, to path. It returns the full shas of HEAD and base.
func Bundle(worktree, base, path string) (string, string, error) {
	git := func(args ...string) (string, error) {
		argv := GitArgv(args[0], args[1:], false)
		return podkit.RunGit(worktree, argv[1:]...)
	}
	head, err := git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", err
	}
	if base, err = git("rev-parse", "--verify", base+"^{commit}"); err != nil {
		return "", "", err
	}
	if head == base {
		return "", "", errors.New("nothing to push: HEAD has no new commits (commit with jingles-git commit first)")
	}
	if _, err := git("merge-base", "--is-ancestor", base, head); err != nil {
		return "", "", fmt.Errorf("HEAD does not descend from %s, so it cannot be pushed", base)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	if _, err := git("bundle", "create", "-q", path, "HEAD", "--not", base, "--remotes"); err != nil {
		return "", "", err
	}
	return head, base, nil
}

// PushMain is jingles-push; it returns the exit code.
func PushMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fail := func(code int, format string, a ...any) int {
		fmt.Fprintf(stderr, "jingles-push: "+format+"\n", a...)
		return code
	}
	var req ghcore.PushRequest
	switch {
	case len(args) == 0:
	case len(args) == 2 && args[0] == "--create" && branchRE.MatchString(args[1]) && !strings.Contains(args[1], ".."):
		req.Create, req.Branch = true, args[1]
	default:
		fmt.Fprintln(stderr, PushUsage)
		return podkit.ExitUsage
	}
	if os.Getenv(core.EnvCheckout) != string(core.CheckoutWrite) {
		return fail(podkit.ExitUsage, "only agents with checkout: write may push")
	}
	worktree, _, err := checkWorktree()
	if err != nil {
		return fail(podkit.ExitUsage, "%v", err)
	}
	vals, err := podkit.RequireEnv(core.EnvRunDir)
	if err != nil {
		return fail(podkit.ExitUsage, "%v", err)
	}
	base := defaultTip
	if !req.Create {
		if base = os.Getenv(core.EnvStartHead); base == "" {
			return fail(podkit.ExitUsage, "$%s is not set", core.EnvStartHead)
		}
	}
	c, err := newProxyClient()
	if err != nil {
		return fail(podkit.ExitUsage, "%v", err)
	}
	// A push goes to the run's own connection, whose adapter owns the checkout.
	conn, err := connection("")
	if err != nil {
		return fail(podkit.ExitUsage, "%v", err)
	}
	head, baseSHA, err := Bundle(worktree, base, filepath.Join(vals[0], ghcore.BundleFile))
	if err != nil {
		return fail(podkit.ExitFailed, "%v", err)
	}
	req.Commit = head
	if req.Create {
		// The default branch may move before the push; the adapter checks the
		// commit against the base it was built on.
		req.Base = baseSHA
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fail(podkit.ExitFailed, "%v", err)
	}
	resp, err := c.Do(ctx, http.MethodPost, "/"+conn+ghcore.PushPath, body)
	if err != nil {
		return fail(podkit.ExitFailed, "%v", err)
	}
	if code := podkit.Report("jingles-push", resp, io.Discard, stderr); code != 0 {
		if code == podkit.ExitFailed {
			stdout.Write(resp.Body)
		}
		return code
	}
	var res ghcore.PushResult
	if err := json.Unmarshal(resp.Body, &res); err != nil || res.Pushed == "" {
		return fail(podkit.ExitFailed, "unexpected answer from api-proxy: %s", strings.TrimSpace(string(resp.Body)))
	}
	fmt.Fprintf(stdout, "Pushed %s to %s.\n", res.Pushed, res.Branch)
	return 0
}
