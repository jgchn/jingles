package cutover

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
)

// Report prints, for each open PR of repos, the newest head each agent's marked
// reviews name: what the engine reads as the agent's last_head at first sight.
// An agent at the PR's current head will not review it again at cutover; one at
// an older head will, once its own rules allow. It writes nothing: the engine
// rebuilds this itself, and the report is the check, before the Go controller
// starts, that today's markers parse.
func Report(ctx context.Context, gh *github.Client, repos []string, out io.Writer) error {
	type counts struct{ current, older int }
	byAgent := map[string]*counts{}
	unmarked := 0
	for _, repo := range repos {
		type pull struct {
			Number int `json:"number"`
			Head   struct {
				SHA string `json:"sha"`
			} `json:"head"`
		}
		prs, err := github.GetAll[pull](ctx, gh, core.TokenRead, "/repos/"+repo+"/pulls?state=open&per_page=100", "")
		if err != nil {
			return fmt.Errorf("listing %s: %w", repo, err)
		}
		slices.SortFunc(prs, func(a, b pull) int { return a.Number - b.Number })
		for _, pr := range prs {
			key := core.SubjectKey{Repo: repo, Number: pr.Number}
			reviews, err := gh.MarkedReviews(ctx, key)
			if err != nil {
				return fmt.Errorf("reviews of %s: %w", key, err)
			}
			last := map[string]string{} // agent to the sha= of its newest marked review
			var agents []string
			for _, r := range reviews {
				if m := r.Marker; m.SHA != "" {
					if _, seen := last[m.Agent]; !seen {
						agents = append(agents, m.Agent)
					}
					last[m.Agent] = m.SHA
				}
			}
			if len(agents) == 0 {
				unmarked++
				fmt.Fprintf(out, "%s at %s: no marked review\n", key, short(pr.Head.SHA))
				continue
			}
			var parts []string
			for _, a := range agents {
				c := byAgent[a]
				if c == nil {
					c = &counts{}
					byAgent[a] = c
				}
				state := "older head"
				if last[a] == pr.Head.SHA {
					state, c.current = "current head", c.current+1
				} else {
					c.older++
				}
				parts = append(parts, fmt.Sprintf("%s reviewed %s (%s)", a, short(last[a]), state))
			}
			fmt.Fprintf(out, "%s at %s: %s\n", key, short(pr.Head.SHA), strings.Join(parts, ", "))
		}
	}
	names := make([]string, 0, len(byAgent))
	for a := range byAgent {
		names = append(names, a)
	}
	slices.Sort(names)
	for _, a := range names {
		fmt.Fprintf(out, "summary: %s reviewed %d open PRs at their current head and %d at an older one\n",
			a, byAgent[a].current, byAgent[a].older)
	}
	fmt.Fprintf(out, "summary: %d open PRs have no marked review\n", unmarked)
	return nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
