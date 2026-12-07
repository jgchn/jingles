// Package push is the push built-in behind pr.push and its create-ref variant
// repo.branch.create (DESIGN 4.4 and 4.9). An agent
// never holds a token that can write: jingles-push bundles the commits HEAD
// gained into the run dir, and this package checks the bundle and pushes it with
// the write token.
//
// The bundle is untrusted input. It is fetched into the repo's mirror with fsck
// on, under a temporary ref, and pushed only if it ends at the commit the agent
// reported, descends from the head the push builds on, and every new commit
// passes the trailer policy. pr.push is a plain fast-forward of the PR branch,
// which must be in the repo itself, while the PR head is still the run's starting
// head or the head this run last pushed. A create-ref push makes a branch that
// does not exist yet, named to the caller's pattern, from the default branch.
// Nothing is ever forced, so a commit that reached GitHub is never taken back.
package push

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/mirror"
)

// MaxBundleBytes caps the bundle a run may hand over.
const MaxBundleBytes = 100 << 20

// Pusher implements ghapi.Pusher.
type Pusher struct {
	Host adapter.Runs // the run's audit: what it pushed before
	// GitHub reads the PR and repo with the read token.
	GitHub *ghclient.Client
	// Mirrors holds the repos' mirrors; its Remote, when set, is pushed to
	// instead of github.com (tests).
	Mirrors *mirror.Mirrors
	RunsDir string // the run dirs, where jingles-push leaves the bundle
	Token   string // the write token
	// BranchPattern is the pattern a create-ref branch name must match in full
	// for run, from config or the grant; nil, or a nil pattern, allows none.
	BranchPattern func(run *core.Run) *regexp.Regexp
}

var _ ghapi.Pusher = (*Pusher)(nil)

// Push checks the run's bundle and pushes it. Refusals are *ghapi.RefusalError:
// 409 when GitHub moved under the run, 403 for everything the run did wrong.
func (p *Pusher) Push(ctx context.Context, run *core.Run, req ghcore.PushRequest) (*ghcore.PushResult, error) {
	if !core.ValidRepo(ghclient.RefOf(run.Subject).Repo) {
		return nil, deny("repo %q is not owner/name", ghclient.RefOf(run.Subject).Repo)
	}
	if req.Create {
		return p.create(ctx, run, req)
	}
	return p.fastForward(ctx, run, req)
}

type pull struct {
	State string `json:"state"`
	Head  struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

// fastForward is pr.push: the PR branch moves forward to req.Commit.
func (p *Pusher) fastForward(ctx context.Context, run *core.Run, req ghcore.PushRequest) (*ghcore.PushResult, error) {
	if run.Subject.Kind != ghcore.KindPR {
		return nil, deny("pr.push needs a PR, and %s is a %s", run.Subject, run.Subject.Kind)
	}
	var pr pull
	if err := p.GitHub.Get(ctx, ghcore.TokenRead, fmt.Sprintf("/repos/%s/pulls/%d", ghclient.RefOf(run.Subject).Repo, ghclient.RefOf(run.Subject).Number), &pr); err != nil {
		return nil, err
	}
	if pr.State != "open" {
		return nil, notNow("the PR is %s", pr.State)
	}
	if pr.Head.Repo == nil || !strings.EqualFold(pr.Head.Repo.FullName, ghclient.RefOf(run.Subject).Repo) || pr.Head.Ref == "" {
		return nil, deny("the PR branch is not in %s itself (a fork?), so it cannot be pushed to", ghclient.RefOf(run.Subject).Repo)
	}
	last, err := p.lastPushed(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if head := pr.Head.SHA; head != run.Version && (last == "" || head != last) {
		return nil, notNow("the PR head moved to %s since this run started at %s", short(head), short(run.Version))
	}
	err = p.verified(ctx, run, req.Commit, pr.Head.SHA, pr.Base.Ref, func(dir, ref string) error {
		// The lease is the head checked above: a branch force-pushed back to an
		// ancestor meanwhile would still take the fast-forward, undoing that push.
		// The commit descends from that head, so the lease forces nothing.
		lease := "--force-with-lease=refs/heads/" + pr.Head.Ref + ":" + pr.Head.SHA
		_, err := mirror.Git(ctx, dir, p.Token, "push", "-q", lease, p.pushURL(ghclient.RefOf(run.Subject).Repo), ref+":refs/heads/"+pr.Head.Ref)
		if rejected(err) {
			return notNow("GitHub refused the fast-forward: %s moved since the check", pr.Head.Ref)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &ghcore.PushResult{Pushed: req.Commit, Branch: pr.Head.Ref}, nil
}

// create is the create-ref variant: a new branch from the default branch.
func (p *Pusher) create(ctx context.Context, run *core.Run, req ghcore.PushRequest) (*ghcore.PushResult, error) {
	var pat *regexp.Regexp
	if p.BranchPattern != nil {
		pat = p.BranchPattern(run)
	}
	switch {
	case pat == nil:
		return nil, deny("no branch pattern lets %s create branches", run.Agent)
	case !fullMatch(pat, req.Branch):
		return nil, deny("branch %q does not match %s", req.Branch, pat)
	}
	if _, err := mirror.Git(ctx, "", "", "check-ref-format", "--branch", req.Branch); err != nil {
		return nil, deny("%q is not a branch name", req.Branch)
	}
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := p.GitHub.Get(ctx, ghcore.TokenRead, "/repos/"+ghclient.RefOf(run.Subject).Repo, &info); err != nil {
		return nil, err
	}
	def := "refs/heads/" + info.DefaultBranch
	dir, url := p.Mirrors.Dir(ghclient.RefOf(run.Subject).Repo), p.pushURL(ghclient.RefOf(run.Subject).Repo)
	if _, err := mirror.Git(ctx, dir, p.Token, "fetch", "-q", "origin", "+"+def+":"+def); err != nil {
		return nil, err
	}
	tip, err := mirror.Git(ctx, dir, "", "rev-parse", "--verify", def+"^{commit}")
	if err != nil {
		return nil, err
	}
	// The run checked out the default branch's tip as its head. A run with none
	// builds on the base jingles-push reports, which the default branch may have
	// moved past since, or failing that on the tip now. Either must still be on
	// the default branch, which also puts its objects in the mirror.
	from := run.Version
	if from == "" {
		from = req.Base
	}
	if from == "" {
		from = tip
	} else if !ancestor(ctx, dir, from, tip) {
		return nil, notNow("this run built on %s, which is no longer on %s", short(from), info.DefaultBranch)
	}
	existing, err := mirror.Git(ctx, dir, p.Token, "ls-remote", url, "refs/heads/"+req.Branch)
	if err != nil {
		return nil, err
	}
	if f := strings.Fields(existing); len(f) > 0 {
		if f[0] == req.Commit {
			// A retry after the push landed: nothing on GitHub changes.
			return &ghcore.PushResult{Pushed: req.Commit, Branch: req.Branch}, nil
		}
		return nil, deny("branch %s already exists, and is never overwritten", req.Branch)
	}
	err = p.verified(ctx, run, req.Commit, from, info.DefaultBranch, func(dir, ref string) error {
		// An empty lease refuses if the branch appeared since the look above.
		lease := "--force-with-lease=refs/heads/" + req.Branch + ":"
		_, err := mirror.Git(ctx, dir, p.Token, "push", "-q", lease, url, ref+":refs/heads/"+req.Branch)
		if rejected(err) {
			return deny("branch %s already exists, and is never overwritten", req.Branch)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &ghcore.PushResult{Pushed: req.Commit, Branch: req.Branch}, nil
}

// verified fetches the run's bundle into the mirror under a temporary ref,
// checks it ends at commit, descends from from, and that every commit it adds
// over from and the base branch passes the trailer policy, then calls push.
func (p *Pusher) verified(ctx context.Context, run *core.Run, commit, from, base string, push func(dir, ref string) error) error {
	bundle := filepath.Join(p.RunsDir, strconv.FormatInt(run.ID, 10), ghcore.BundleFile)
	switch st, err := os.Lstat(bundle); {
	case errors.Is(err, os.ErrNotExist):
		return deny("%s is missing from the run dir", ghcore.BundleFile)
	case err != nil:
		return err
	case !st.Mode().IsRegular():
		return deny("%s is not a regular file", ghcore.BundleFile)
	case st.Size() > MaxBundleBytes:
		return deny("%s is larger than %d bytes", ghcore.BundleFile, MaxBundleBytes)
	}
	dir := p.Mirrors.Dir(ghclient.RefOf(run.Subject).Repo)
	ref := fmt.Sprintf("refs/jingles/push/%d", run.ID)
	defer func() {
		// The ref only held the bundle for checking; the objects stay for the next push.
		_, _ = mirror.Git(context.WithoutCancel(ctx), dir, "", "update-ref", "-d", ref)
	}()
	if _, err := mirror.Git(ctx, dir, "", "-c", "fetch.fsckObjects=true", "fetch", "-q", bundle, "+HEAD:"+ref); err != nil {
		return deny("%s does not verify: %v", ghcore.BundleFile, err)
	}
	tip, err := mirror.Git(ctx, dir, "", "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return err
	}
	if tip != commit {
		return deny("%s does not end at %s but at %s", ghcore.BundleFile, short(commit), short(tip))
	}
	if !ancestor(ctx, dir, from, ref) {
		return deny("%s does not descend from %s, so it is not a fast-forward", short(commit), short(from))
	}
	if err := checkMessages(ctx, dir, ref, from, base); err != nil {
		return err
	}
	return push(dir, ref)
}

// checkMessages refuses a commit that ref adds over from and the base branch
// (what prcheck reads: base..head) and that breaks the trailer policy.
func checkMessages(ctx context.Context, dir, ref, from, base string) error {
	args := []string{"log", "-z", "--format=%H%n%B", ref, "--not", from}
	if base != "" {
		args = append(args, "refs/heads/"+base)
	}
	out, err := mirror.Git(ctx, dir, "", args...)
	if err != nil {
		return err
	}
	var bad []string
	for _, entry := range strings.Split(out, "\x00") {
		sha, message, _ := strings.Cut(strings.Trim(entry, "\n"), "\n")
		if sha == "" {
			continue
		}
		for _, problem := range TrailerProblems(message) {
			bad = append(bad, short(sha)+": "+problem)
		}
	}
	if len(bad) > 0 {
		return deny("commit messages break the repo's trailer policy (X20): %s", strings.Join(bad, "; "))
	}
	return nil
}

// lastPushed is the commit this run's last successful push left at the tip, or "".
func (p *Pusher) lastPushed(ctx context.Context, runID int64) (string, error) {
	entries, err := p.Host.RunAudit(ctx, runID)
	if err != nil {
		return "", err
	}
	last := ""
	for _, e := range entries {
		// A push is asked for under the run's own connection.
		if e.Path == "/"+e.Subject.Origin+ghcore.PushPath && e.Outcome == core.AuditOK && e.ResponseID != "" {
			last = e.ResponseID
		}
	}
	return last, nil
}

func (p *Pusher) pushURL(repo string) string {
	base := p.Mirrors.Remote
	if base == "" {
		base = mirror.GitHubURL
	}
	return strings.TrimSuffix(base, "/") + "/" + repo + ".git"
}

// ancestor reports whether a is an ancestor of b; an unknown commit is not.
func ancestor(ctx context.Context, dir, a, b string) bool {
	_, err := mirror.Git(ctx, dir, "", "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// rejected reports whether a push failed because the remote ref was not what it
// had to be: moved on, or there already.
func rejected(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "[rejected]") || strings.Contains(s, "stale info") || strings.Contains(s, "non-fast-forward")
}

// fullMatch anchors re at both ends: its leftmost match need not be its longest.
func fullMatch(re *regexp.Regexp, s string) bool {
	anchored, err := regexp.Compile(`^(?:` + re.String() + `)$`)
	return err == nil && anchored.MatchString(s)
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func deny(format string, args ...any) error {
	return &ghapi.RefusalError{Status: http.StatusForbidden, Reason: fmt.Sprintf(format, args...)}
}

func notNow(format string, args ...any) error {
	return &ghapi.RefusalError{Status: http.StatusConflict, Reason: fmt.Sprintf(format, args...)}
}
