package scenarios

import (
	"slices"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapters/github/client"
)

// Scenarios for what the shipped agent files declare beyond the PR loop: the
// reviewer's last_end rule, the issue agents, and paused: in config.

type issueOpt func(*ghclient.Issue)

// issue is frank's open issue #n, unowned, with no comments of Jingles'.
func issue(n int, opts ...issueOpt) *ghclient.Issue {
	is := &ghclient.Issue{Origin: "github", Repo: repo, Number: n, Title: "Crash on start", AuthorLogin: "frank", State: "open",
		BodyHash: "body-1", CreatedAt: t0.Add(-time.Hour), UpdatedAt: t0.Add(-time.Hour)}
	for _, o := range opts {
		o(is)
	}
	return is
}

func assigned(logins ...string) issueOpt { return func(is *ghclient.Issue) { is.Assignees = logins } }
func body(hash string) issueOpt          { return func(is *ghclient.Issue) { is.BodyHash = hash } }
func closed(is *ghclient.Issue)          { is.State = "closed" }

// closedBy is the issue closed by login at at.
func closedBy(login string, at time.Time) issueOpt {
	return func(is *ghclient.Issue) { is.State, is.ClosedBy, is.ClosedAt = "closed", login, at }
}
func commentAt(at time.Time) issueOpt { return func(is *ghclient.Issue) { is.HumanActivityAt = at } }
func by(login string) issueOpt        { return func(is *ghclient.Issue) { is.AuthorLogin = login } }

// asked is the issue reviewer's ask of erin at at, with reactions.
func asked(id int64, at time.Time, reactions map[string]int) issueOpt {
	return func(is *ghclient.Issue) {
		is.Asks = map[string]ghclient.Ask{"issue-reviewer": {CommentID: id, Mentions: []string{"erin"}, CreatedAt: at, Reactions: reactions}}
	}
}

func TestShippedAgentScenarios(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edits []func(*string, map[string]string)
		run   func(t *testing.T, h *ghHarness)
	}{
		{
			// test_done_pr_wakes_only_on_new_commits_or_requests
			name: "a finished review wakes on a request, not a comment",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				h.gh.set(pr(1, checks(green), human(h.Clock.Now())))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a")
				h.gh.set(pr(1, checks(green), human(h.Clock.Now()), requested(h.Clock.Now())))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "reviewer/requested/running/a")
			},
		},
		{
			// test_waiting_pr_wakes_on_a_comment
			name: "an unfinished review wakes on a comment",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(2, checks(green)))
				h.step()
				h.finish(2, "CONTINUE", "") // alice's PR: no fixer
				h.gh.set(pr(2, checks(green), human(h.Clock.Now())))
				h.step()
				h.wantRuns(2, "reviewer/first_sight/succeeded/a", "reviewer/human/running/a")
			},
		},
		{
			name:  "paused: in config stops runs from starting",
			edits: []func(*string, map[string]string){withConfig("limits: {", "paused: true\nlimits: {")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.step()
				h.wantRuns(1, "reviewer/first_sight/queued/a")
				if len(h.Launcher.Launched) != 0 {
					t.Errorf("launched %d runs while paused", len(h.Launcher.Launched))
				}
			},
		},
		{
			// test_human_comment_on_my_pr_runs_the_fixer
			name: "a person's comment on my PR goes to the fixer",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.finish(1, "DONE", "")
				h.gh.set(pr(1, mine, checks(green), human(h.Clock.Now())))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a", "fixer/human/running/a")
			},
		},
		{
			// test_human_comment_goes_to_reviewer_when_fixer_ignores_comments
			name:  "with the fixer ignoring comments, the reviewer takes them",
			edits: []func(*string, map[string]string){withConfig("limits: {", "agent_settings: { fixer: { respond_to_human_comments: false } }\nlimits: {")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.finish(1, "DONE", "")
				h.gh.set(pr(1, mine, checks(green), human(h.Clock.Now())))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a", "reviewer/human/running/a")
			},
		},
		{
			// test_pr_closed_during_run_gets_no_follow_up
			name: "a PR closed during a run gets no follow-up",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.gh.set(pr(1, mine, checks(green), state("closed")))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a")
			},
		},
		{
			// test_a_final_review_of_the_held_head_consumes_the_hold
			name: "a final review of the held head consumes the hold; a CONTINUE keeps it",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(pending)))
				h.gh.set(pr(2, checks(pending)))
				h.step() // both held for CI
				at := h.Clock.Now()
				h.gh.set(pr(1, checks(pending), requested(at)))
				h.gh.set(pr(2, checks(pending), requested(at)))
				h.step() // a re-request is answered now, CI or not
				h.finish(1, "READY", "")
				h.finish(2, "CONTINUE", "")
				h.gh.quietly(pr(1, checks(green), requested(at)))
				h.gh.quietly(pr(2, checks(green), requested(at)))
				h.step()
				h.wantRuns(1, "reviewer/requested/succeeded/a")
				h.wantRuns(2, "reviewer/requested/succeeded/a", "reviewer/first_sight/running/a")
			},
		},
		{
			// test_issue_watcher: new issue, edited, unassigned, reopened
			name: "an issue is reviewed at first sight and wakes on edits, losing its owner, and a reopen",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(101))
				h.step()
				h.finish(101, "NOTHING", "no change")
				h.gh.setIssue(issue(101, body("body-2")))
				h.step()
				h.finish(101, "NOTHING", "")
				h.gh.setIssue(issue(101, body("body-2"), assigned("erin")))
				h.step()
				h.gh.setIssue(issue(101, body("body-2")))
				h.step()
				h.finish(101, "NOTHING", "")
				h.gh.setIssue(issue(101, body("body-2"), closed))
				h.step()
				h.gh.setIssue(issue(101, body("body-2")))
				h.step()
				h.wantRuns(101, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/edited/succeeded/-",
					"issue-reviewer/unowned/succeeded/-", "issue-reviewer/reopened/running/-")
			},
		},
		{
			// test_without_backfill_old_issues_wait_for_a_change
			name:  "without backfill an issue waits for a change",
			edits: []func(*string, map[string]string){withConfig("limits: {", "agent_settings: { issues: { backfill: false } }\nlimits: {")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(120))
				h.step()
				h.wantRuns(120)
				h.gh.setIssue(issue(120, commentAt(h.Clock.Now())))
				h.step()
				h.wantRuns(120, "issue-reviewer/human/running/-")
			},
		},
		{
			// A run that said nothing still leaves the issue watched: the next
			// person's comment brings the reviewer back.
			name: "a comment after a silent run brings the reviewer back",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(121))
				h.step()
				h.finish(121, "NOTHING", "")
				h.step()
				h.wantRuns(121, "issue-reviewer/first_sight/succeeded/-")
				h.gh.setIssue(issue(121, commentAt(h.Clock.Now())))
				h.step()
				h.wantRuns(121, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/human/running/-")
			},
		},
		{
			// test_new_issue_and_human_comments_start_the_reviewer_but_jingles_comments_dont,
			// without backfill: only the first watch's backlog waits.
			name:  "without backfill a new issue is still reviewed",
			edits: []func(*string, map[string]string){withConfig("limits: {", "agent_settings: { issues: { backfill: false } }\nlimits: {")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(120))
				h.step()
				h.at(time.Hour)
				h.gh.setIssue(issue(122, func(is *ghclient.Issue) { is.CreatedAt = h.Clock.Now() }))
				h.step()
				h.wantRuns(120)
				h.wantRuns(122, "issue-reviewer/first_sight/running/-")
				// A restart keeps when the agent first watched the repo.
				h.Restart()
				h.gh.listed = map[int]int{}
				h.gh.setIssue(issue(123, func(is *ghclient.Issue) { is.CreatedAt = t0.Add(-time.Minute) }))
				h.step()
				h.wantRuns(123)
			},
		},
		{
			// Found on the cluster: an issue opened outside the grant (here with a
			// skipped label) got a baseline then, so when the label came off nothing
			// ran: a label is no trigger, and first sight was spent.
			name: "a subject that enters the grant later gets its first sight then",
			edits: []func(*string, map[string]string){withConfig("limits: {",
				"agent_settings: { issues: { backfill: false, repos: { "+repo+": { skip_labels: [wontfix] } } } }\nlimits: {")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(120))
				h.step()
				h.at(time.Hour)
				h.gh.setIssue(issue(124, func(is *ghclient.Issue) { is.CreatedAt, is.Labels = h.Clock.Now(), []string{"wontfix"} }))
				h.step()
				h.wantRuns(124)
				created := h.Clock.Now()
				h.gh.setIssue(issue(124, func(is *ghclient.Issue) { is.CreatedAt, is.UpdatedAt = created, h.Clock.Now() }))
				h.step()
				h.wantRuns(124, "issue-reviewer/first_sight/running/-")
			},
		},
		{
			// An ask the store forgot: the first sight of an issue with an ask holds it as the asked trigger would have.
			name:  "an ask open at first sight is held until it is answered",
			edits: []func(*string, map[string]string){withConfig("limits: {", "agent_settings: { issues: { backfill: false } }\nlimits: {")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(130, asked(9, t0.Add(-time.Hour), nil)))
				h.gh.setIssue(issue(131))
				h.step()
				h.wantRuns(130)
				h.wantRuns(131)
				if st := h.agentSubject("issue-reviewer", 130); st.HoldSince.IsZero() {
					t.Fatalf("the ask is not held: %+v", st)
				}
				h.gh.quietIssue(issue(130, asked(9, t0.Add(-time.Hour), map[string]int{"heart": 1})))
				h.step()
				h.wantRuns(130, "issue-reviewer/first_sight/running/-")
			},
		},
		{
			// With backfill, an issue without an ask still runs at first sight.
			name:  "first sight without an ask is not held",
			edits: nil,
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(131))
				h.step()
				h.wantRuns(131, "issue-reviewer/first_sight/running/-")
			},
		},
		{
			// test_asks_on_an_issue_closed_meanwhile_lapse
			name: "an ask on an issue closed meanwhile lapses",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(121))
				h.step()
				h.finish(121, "ACTED", "")
				at := h.Clock.Now()
				h.gh.setIssue(issue(121, asked(5, at, nil)))
				h.step()
				h.gh.setIssue(issue(121, asked(5, at, map[string]int{"+1": 1}), closedBy("frank", h.Clock.Now())))
				h.step()
				h.step()
				h.wantRuns(121, "issue-reviewer/first_sight/succeeded/-")
				if st := h.agentSubject("issue-reviewer", 121); !st.HoldSince.IsZero() {
					t.Errorf("the hold outlived the close: %+v", st)
				}
			},
		},
		{
			// test_issue_watcher: a comment on an issue Jingles closed may ask to
			// reopen it; nothing else on a closed issue starts a run
			name: "a comment on an issue I closed in the last 14 days brings the reviewer back",
			run: func(t *testing.T, h *ghHarness) {
				now := h.Clock.Now()
				h.gh.setIssue(issue(110))
				h.step()
				h.finish(110, "ACTED", "closed")
				h.gh.setIssue(issue(110, closedBy(owner, now)))
				h.step()
				h.wantRuns(110, "issue-reviewer/first_sight/succeeded/-") // its own close
				h.gh.setIssue(issue(110, closedBy(owner, now), commentAt(h.Clock.Now())))
				h.step()
				h.wantRuns(110, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/human/running/-")
				h.finish(110, "REOPENED", "")
				h.gh.setIssue(issue(110, commentAt(now)))
				h.step()
				h.wantRuns(110, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/human/succeeded/-")

				// Closed by someone else, too long ago, or before the engine saw it.
				h.gh.setIssue(issue(111))
				h.gh.setIssue(issue(112))
				h.step()
				h.finish(111, "NOTHING", "")
				h.finish(112, "NOTHING", "")
				h.gh.setIssue(issue(111, closedBy("frank", h.Clock.Now())))
				h.gh.setIssue(issue(112, closedBy(owner, h.Clock.Now().Add(-15*24*time.Hour))))
				h.gh.setIssue(issue(113, closedBy(owner, h.Clock.Now())))
				h.step()
				h.wantRuns(113) // first seen closed: a baseline, no first sight
				h.gh.setIssue(issue(111, closedBy("frank", h.Clock.Now()), commentAt(h.Clock.Now())))
				h.gh.setIssue(issue(112, closedBy(owner, h.Clock.Now().Add(-15*24*time.Hour)), commentAt(h.Clock.Now())))
				h.gh.setIssue(issue(113, closedBy(owner, h.Clock.Now()), commentAt(h.Clock.Now())))
				h.step()
				h.wantRuns(111, "issue-reviewer/first_sight/succeeded/-")
				h.wantRuns(112, "issue-reviewer/first_sight/succeeded/-")
				// Closed by me (Jingles, perhaps the Python one) before the engine saw it.
				h.wantRuns(113, "issue-reviewer/human/running/-")
			},
		},
		{
			// test_follow_asks: a thumbs-up brings the reviewer back to assign
			name: "an ask posted during a run is held until a reaction",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(102))
				h.step()
				// The run asks erin; the watch sees the ask while it still runs.
				h.gh.setIssue(issue(102, asked(9, h.Clock.Now(), nil)))
				h.step()
				h.finish(102, "ACTED", "")
				for range 3 {
					h.step()
				}
				h.wantRuns(102, "issue-reviewer/first_sight/succeeded/-")
				if st := h.agentSubject("issue-reviewer", 102); st.HoldSince.IsZero() || st.HoldTrigger != "asked" {
					t.Fatalf("hold after the run = %+v; want the ask held", st)
				}
				h.gh.quietIssue(issue(102, asked(9, t0, map[string]int{"+1": 1}))) // a reaction moves no updated_at
				h.step()
				h.wantRuns(102, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/asked/running/-")
				if st := h.agentSubject("issue-reviewer", 102); !st.HoldSince.IsZero() {
					t.Errorf("the hold outlived its run: %+v", st)
				}
			},
		},
		{
			// test_follow_asks: no answer within issues.ask_timeout
			name: "an unanswered ask lapses after the timeout, not at dormancy",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(103))
				h.step()
				h.finish(103, "ACTED", "")
				h.gh.setIssue(issue(103, asked(9, h.Clock.Now(), nil)))
				h.step()
				h.at(49 * time.Hour)
				if st := h.agentSubject("issue-reviewer", 103); st.Dormant || st.HoldSince.IsZero() {
					t.Fatalf("at 49h: %+v; want the ask still held", st)
				}
				h.at(71 * time.Hour)
				h.wantRuns(103, "issue-reviewer/first_sight/succeeded/-")
				h.at(73 * time.Hour)
				h.wantRuns(103, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/asked/running/-")
			},
		},
		{
			// test_follow_asks: a thumbs-down brings the reviewer back too
			name: "a thumbs-down on an ask releases it",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(104))
				h.step()
				h.finish(104, "ACTED", "")
				h.gh.setIssue(issue(104, asked(9, h.Clock.Now(), nil)))
				h.step()
				h.gh.quietIssue(issue(104, asked(9, h.Clock.Now(), map[string]int{"-1": 1, "eyes": 2})))
				h.step()
				h.wantRuns(104, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/asked/running/-")
			},
		},
		{
			name: "an issue I opened is rechecked every issues.recheck_every, others are not",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(106, by(owner)))
				h.gh.setIssue(issue(107))
				h.step()
				h.finish(106, "NOTHING", "")
				h.finish(107, "NOTHING", "")
				h.step()
				h.wantRuns(106, "issue-reviewer/first_sight/succeeded/-")
				// Each jump of a day moves #106's recheck slot once.
				h.at(24 * time.Hour)
				h.wantRuns(106, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/recheck/running/-")
				h.step()
				h.step()
				h.wantRuns(106, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/recheck/running/-")
				h.finish(106, "NOTHING", "")
				h.at(48 * time.Hour)
				h.wantRuns(106, "issue-reviewer/first_sight/succeeded/-", "issue-reviewer/recheck/succeeded/-", "issue-reviewer/recheck/running/-")
				h.wantRuns(107, "issue-reviewer/first_sight/succeeded/-")
			},
		},
		{
			// test_issue_implementer_trigger, test_needs_input_answer_brings_it_back
			name: "the implementer starts when I'm assigned and comes back for an answer",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(105))
				h.step()
				h.finish(105, "NOTHING", "")
				h.gh.setIssue(issue(105, assigned(owner)))
				h.step()
				h.finish(105, "NEEDS_INPUT", "which flag?")
				h.gh.setIssue(issue(105, assigned(owner), commentAt(h.Clock.Now())))
				h.step()
				h.finish(105, "DONE", "implemented") // one run at a time: the implementer was queued first
				h.step()
				h.finish(105, "NOTHING", "")
				h.gh.setIssue(issue(105, assigned(owner), commentAt(h.Clock.Now())))
				h.step()
				h.finish(105, "NOTHING", "")
				h.step()
				h.wantRuns(105, "issue-reviewer/first_sight/succeeded/-", "issue-implementer/assigned/succeeded/-",
					"issue-implementer/answered/succeeded/-", "issue-reviewer/human/succeeded/-",
					"issue-reviewer/human/succeeded/-") // done: a comment no longer wakes it
			},
		},
		{
			// test_already_done_brings_the_reviewer_back
			name: "an implementer that finds it done hands the issue to the reviewer",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(106))
				h.step()
				h.finish(106, "NOTHING", "")
				h.gh.setIssue(issue(106, assigned(owner)))
				h.step()
				h.finish(106, "ALREADY_DONE", "fixed by #12")
				h.step()
				h.wantRuns(106, "issue-reviewer/first_sight/succeeded/-", "issue-implementer/assigned/succeeded/-",
					"issue-reviewer/next/running/-")
			},
		},
		{
			// test_blocked_implementer_pings
			name: "a blocked implementer pings",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.setIssue(issue(107, assigned("erin")))
				h.step()
				h.finish(107, "NOTHING", "")
				h.gh.setIssue(issue(107, assigned("erin", owner)))
				h.step()
				h.finish(107, "BLOCKED", "too big")
				h.step()
				if got := h.Pings.Kinds(); !slices.Contains(got, "blocked") {
					t.Errorf("pings = %v, want blocked", got)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.edits...)
			tc.run(t, h)
		})
	}
}
