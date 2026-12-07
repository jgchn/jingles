package githubtest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

// Seed is what a fake starts with, as fakegithub's -seed file gives it.
type Seed struct {
	PRs    []SeedPR    `json:"prs"`
	Issues []SeedIssue `json:"issues"`
}

// SeedPR is a PR to open; with a bare repo its branch is made there if it is
// not yet.
type SeedPR struct {
	Author    string       `json:"author"`
	Title     string       `json:"title"`
	Body      string       `json:"body"`
	Branch    string       `json:"branch"`
	Requested []string     `json:"requested"` // logins asked to review
	Reviews   []SeedReview `json:"reviews"`   // reviews of mine, as AddReview posts them
}

// SeedReview is a review of mine on a seeded PR: a marked approval of an older
// commit, say, for an end action to dismiss.
type SeedReview struct {
	State  string `json:"state"`  // APPROVED, say
	Commit string `json:"commit"` // the commit reviewed; empty means the PR's head
	Body   string `json:"body"`
}

// SeedIssue is an issue to open.
type SeedIssue struct {
	Author    string   `json:"author"`
	Title     string   `json:"title"`
	Assignees []string `json:"assignees"`
}

// Apply opens what s lists, PRs first, and returns their numbers in order.
func (f *Fake) Apply(s Seed) ([]int, error) {
	var out []int
	for _, p := range s.PRs {
		if p.Branch == "" {
			return out, errors.New("seed: a PR needs a branch")
		}
		if bare := f.Bare(); bare != "" {
			if base(bare, p.Branch) != p.Branch {
				Branch(bare, p.Branch, map[string]string{p.Branch + ".txt": p.Title + "\n"})
			}
		}
		n := f.AddPR(p.Author, p.Title, p.Body, p.Branch)
		f.Change(n, func(s *Subject) {
			for _, l := range p.Requested {
				s.RequestReview(l, f.o.Now())
			}
		})
		for _, r := range p.Reviews {
			commit := r.Commit
			if commit == "" {
				commit = f.Head(n)
			}
			f.AddReview(n, r.State, commit, r.Body)
		}
		out = append(out, n)
	}
	for _, i := range s.Issues {
		n := f.AddIssue(i.Author, i.Title)
		f.Change(n, func(s *Subject) { s.Assignees = append(s.Assignees, i.Assignees...) })
		out = append(out, n)
	}
	return out, nil
}

// InitRepo makes repo's bare git repo under remotes, as Options.Remotes holds
// it, with a main branch of one commit, and returns its path. Like Git, it
// panics on a failure.
func InitRepo(remotes, repo string) string {
	bare := filepath.Join(abs(remotes), repo+".git")
	must(os.MkdirAll(bare, 0o755))
	Git(bare, "init", "-q", "--bare", "-b", "main")
	Branch(bare, "main", map[string]string{"README.md": "# " + repo + "\n"})
	return bare
}

// Branch commits files onto branch in bare, from its tip, else from main (or
// as main's first commit), and returns the new tip. Like Git, it panics on a
// failure.
func Branch(bare, branch string, files map[string]string) string {
	work, err := os.MkdirTemp("", "githubtest")
	must(err)
	defer os.RemoveAll(work)
	Git(work, "init", "-q", "-b", branch)
	if from := base(bare, branch); from != "" {
		Git(work, "fetch", "-q", bare, from)
		Git(work, "reset", "-q", "--hard", "FETCH_HEAD")
	}
	for name, text := range files {
		must(os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755))
		must(os.WriteFile(filepath.Join(work, name), []byte(text), 0o644))
	}
	Git(work, "add", "-A")
	Git(work, "commit", "-q", "-m", "Add "+branch)
	Git(work, "push", "-q", bare, "HEAD:refs/heads/"+branch)
	return Git(work, "rev-parse", "HEAD")
}

// base is the branch a commit onto branch starts from: branch itself, else
// main, else none.
func base(bare, branch string) string {
	for _, b := range []string{branch, "main"} {
		if exec.Command("git", "-C", bare, "rev-parse", "--verify", "--quiet", "refs/heads/"+b).Run() == nil {
			return b
		}
	}
	return ""
}

// abs is dir made absolute, as git, which runs elsewhere, needs it.
func abs(dir string) string {
	a, err := filepath.Abs(dir)
	must(err)
	return a
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
