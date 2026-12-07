package runpod

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// pushSetup is a write checkout of PR 7 with jingles-push's env and a fake
// api-proxy that accepts pushes.
func pushSetup(t *testing.T) (wt string, m testMirror, runDir string, p *fakeProxy) {
	t.Helper()
	wt, m = gitRepo(t, true)
	runDir = t.TempDir()
	t.Setenv(core.EnvRunDir, runDir)
	t.Setenv(core.EnvStartHead, m.head)
	p = newFakeProxy(t)
	p.respond = func(r recorded) (int, string) {
		var req ghcore.PushRequest
		json.Unmarshal(r.Body, &req)
		b, _ := json.Marshal(ghcore.PushResult{Pushed: req.Commit, Branch: "fix-branch"})
		return 200, string(b)
	}
	return wt, m, runDir, p
}

func commitFile(t *testing.T, wt, name, text, msg string) {
	t.Helper()
	writeFile(t, filepath.Join(wt, name), text)
	for _, args := range [][]string{{"add", name}, {"commit", "-qm", msg}} {
		if code, _, errs := runGitMain(args...); code != 0 {
			t.Fatalf("%v: %s", args, errs)
		}
	}
}

func TestPushBundlesTheNewCommits(t *testing.T) {
	wt, m, runDir, p := pushSetup(t)
	commitFile(t, wt, "a.go", "package a // fixed\n", "Fix a")
	commitFile(t, wt, "b.go", "package a\n", "Add b")
	head := gitT(t, wt, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(wt, "dirty.go"), "uncommitted\n")

	r := runMain(PushMain)
	if r.code != 0 || r.stdout != "Pushed "+head+" to fix-branch.\n" {
		t.Fatalf("%+v", r)
	}
	sent := p.sent()
	var req ghcore.PushRequest
	if len(sent) != 1 || sent[0].RawPath != "/github"+ghcore.PushPath || sent[0].Method != "POST" ||
		sent[0].Auth != "Bearer run-token-value" || json.Unmarshal(sent[0].Body, &req) != nil ||
		req != (ghcore.PushRequest{Commit: head}) {
		t.Fatalf("sent %+v", sent)
	}

	bundle := filepath.Join(runDir, ghcore.BundleFile)
	if heads := gitT(t, wt, "bundle", "list-heads", bundle); heads != head+" HEAD" {
		t.Errorf("bundle heads = %q", heads)
	}
	// The mirror has every prerequisite, which is the run's starting head only.
	if req := prerequisites(t, m.mirror, bundle); len(req) != 1 || req[0] != m.head {
		t.Errorf("prerequisites = %v, want the starting head", req)
	}
	// Exactly the two new commits travel.
	tmp := filepath.Join(t.TempDir(), "check.git")
	gitT(t, "", "clone", "-q", "--bare", m.mirror, tmp)
	gitT(t, "", "--git-dir", tmp, "fetch", "-q", bundle, "HEAD:refs/heads/pushed")
	if n := gitT(t, "", "--git-dir", tmp, "rev-list", "--count", m.head+"..pushed"); n != "2" {
		t.Errorf("bundle carries %s commits, want 2", n)
	}
}

// prerequisites lists the commits a bundle needs, as the mirror verifies it.
func prerequisites(t *testing.T, mirror, bundle string) []string {
	t.Helper()
	_, after, _ := strings.Cut(gitT(t, "", "--git-dir", mirror, "bundle", "verify", bundle), "The bundle requires")
	_, after, _ = strings.Cut(after, "\n")
	var out []string
	for _, line := range strings.Split(after, "\n") {
		if strings.HasPrefix(line, "The bundle") {
			break
		}
		if f := strings.Fields(line); len(f) > 0 {
			out = append(out, f[0])
		}
	}
	return out
}

func TestPushLeavesOutWhatTheMirrorHas(t *testing.T) {
	wt, m, runDir, _ := pushSetup(t)
	commitFile(t, wt, "a.go", "package a // fixed\n", "Fix a")
	// The base branch moves on in the mirror; the fixer merges it.
	writeFile(t, filepath.Join(m.src, "base.go"), "package a\n")
	gitT(t, m.src, "add", ".")
	gitT(t, m.src, "commit", "-qm", "base change")
	gitT(t, "", "--git-dir", m.mirror, "fetch", "-q", m.src, "+refs/heads/*:refs/heads/*")
	baseTip := gitT(t, m.src, "rev-parse", "HEAD")
	gitT(t, wt, "fetch", "-q", "origin") // what the worktree's clone would have seen
	if code, _, errs := runGitMain("merge", "origin/main"); code != 0 {
		t.Fatal(errs)
	}
	if r := runMain(PushMain); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	req := prerequisites(t, m.mirror, filepath.Join(runDir, ghcore.BundleFile))
	if !slices.Contains(req, baseTip) {
		t.Errorf("the base branch's commit should be a prerequisite, not in the bundle: %v", req)
	}
}

func TestPushCreatesABranchFromTheDefaultTip(t *testing.T) {
	wt, m, _, p := pushSetup(t)
	t.Setenv(core.EnvStartHead, "")
	commitFile(t, wt, "new.go", "package a\n", "Implement the issue")
	head := gitT(t, wt, "rev-parse", "HEAD")
	if r := runMain(PushMain, "--create", "jingles/issue-2819"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	var req ghcore.PushRequest
	json.Unmarshal(p.sent()[0].Body, &req)
	if req != (ghcore.PushRequest{Commit: head, Branch: "jingles/issue-2819", Create: true, Base: m.head}) {
		t.Errorf("request = %+v", req)
	}
	if got := gitT(t, wt, "rev-parse", defaultTip); got != m.head {
		t.Errorf("default tip = %s, want %s", got, m.head)
	}
}

func TestPushRefusals(t *testing.T) {
	wt, _, _, p := pushSetup(t)
	commitFile(t, wt, "a.go", "package a // fixed\n", "Fix a")
	p.respond = refuse(409, "the PR head moved since the run started")
	if r := runMain(PushMain); r.code != podkit.ExitRefused || !strings.Contains(r.stderr, "refused: the PR head moved") {
		t.Errorf("409: %+v", r)
	}
	p.respond = func(recorded) (int, string) { return 500, `{"message":"boom"}` }
	if r := runMain(PushMain); r.code != podkit.ExitFailed || !strings.Contains(r.stderr, "HTTP 500") {
		t.Errorf("500: %+v", r)
	}
}

func TestPushRefusesBeforeCallingTheProxy(t *testing.T) {
	_, m, runDir, p := pushSetup(t)
	if r := runMain(PushMain); r.code != podkit.ExitFailed || !strings.Contains(r.stderr, "nothing to push") {
		t.Errorf("no commits: %+v", r)
	}
	for _, argv := range [][]string{{"--create"}, {"--create", "-x"}, {"--create", "a..b"}, {"--force"}, {"--create", "a", "b"}} {
		if r := runMain(PushMain, argv...); r.code != podkit.ExitUsage {
			t.Errorf("%v: %+v", argv, r)
		}
	}
	t.Setenv(core.EnvCheckout, string(core.CheckoutRead))
	if r := runMain(PushMain); r.code != podkit.ExitUsage || !strings.Contains(r.stderr, "checkout: write") {
		t.Errorf("read checkout: %+v", r)
	}
	t.Setenv(core.EnvCheckout, string(core.CheckoutWrite))
	t.Setenv(core.EnvCheckoutSource, m.mirror+"x")
	if r := runMain(PushMain); r.code != podkit.ExitUsage {
		t.Errorf("config mismatch: %+v", r)
	}
	if len(p.sent()) != 0 {
		t.Errorf("sent %d requests", len(p.sent()))
	}
	if _, err := os.Stat(filepath.Join(runDir, ghcore.BundleFile)); err == nil {
		t.Error("wrote a bundle")
	}
}

func TestPushRefusesHistoryThatDoesNotDescend(t *testing.T) {
	wt, _, _, p := pushSetup(t)
	gitT(t, wt, "checkout", "-q", "--orphan", "other")
	commitFile(t, wt, "x.go", "package x\n", "Unrelated")
	if r := runMain(PushMain); r.code != podkit.ExitFailed || !strings.Contains(r.stderr, "does not descend") {
		t.Errorf("%+v", r)
	}
	if len(p.sent()) != 0 {
		t.Error("sent a request")
	}
}
