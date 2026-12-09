package scenarios

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/markers"
	"github.com/jgchn/jingles/engine/harness"
)

var codecovRed = ghclient.CheckRun{Name: "codecov/patch", Status: "completed", Conclusion: "failure"}

func managed(posting string) func(*string, map[string]string) {
	return func(cfg *string, _ map[string]string) {
		*cfg = strings.Replace(*cfg, "posting: { default: auto }", "posting: "+posting, 1)
	}
}

func withConfig(old, new string) func(*string, map[string]string) {
	return func(cfg *string, _ map[string]string) { *cfg = strings.Replace(*cfg, old, new, 1) }
}

// The scenarios port tests/test_core_statemachine.py, test_core_poller.py,
// test_jobs_launcher.py (queue and run lifecycle), and test_chime_pings.py; each
// names the Python test(s) it stands for.
func TestScenarios(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edits []func(*string, map[string]string)
		run   func(t *testing.T, h *ghHarness)
	}{
		{
			// test_review_requested_pr_gets_reviewer, test_first_request_waits_for_ci,
			// test_new_commits_are_reviewed_once_ci_passes
			name: "a new PR is held until CI passes",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(pending)))
				h.step()
				h.wantRuns(1)
				if st := h.agentSubject("pr-reviewer", 1); st.HoldVersion != shaA || st.HoldTrigger != "first_sight" {
					t.Errorf("hold = %+v", st)
				}
				h.gh.quietly(pr(1, checks(green))) // CI finishing does not move updated_at
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a")
				spec := h.Launcher.Launched[0]
				r := h.runs(1)[0]
				if spec.Image != "agent-img" || spec.Checkout != core.CheckoutRead || !spec.Sandbox ||
					spec.Model != "claude-opus-5-5" || core.HashToken(spec.Token) != r.TokenHash || r.AgentsConfigMap != "agents-1" {
					t.Errorf("launch = %+v, run = %+v", spec, r)
				}
			},
		},
		{
			// test_red_ci_holds_and_a_new_push_restarts_the_hold
			name: "new commits restart the hold",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(red)))
				h.step()
				h.at(time.Hour)
				h.wantRuns(1)
				h.gh.set(pr(1, head(shaB), checks(pending)))
				h.at(2 * time.Hour)
				if st := h.agentSubject("pr-reviewer", 1); !st.HoldSince.Equal(t0.Add(2*time.Hour)) || st.HoldVersion != shaB {
					t.Errorf("hold after a push = %v on %s", st.HoldSince, st.HoldVersion)
				}
				h.gh.quietly(pr(1, head(shaB), checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/new_code/running/b") // one run, of the last push
			},
		},
		{
			// test_a_head_without_checks_is_reviewed_after_five_minutes
			name: "no checks for 5 minutes opens the hold",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1))
				h.at(time.Minute) // held from here
				h.at(5 * time.Minute)
				h.wantRuns(1)
				h.at(6 * time.Minute)
				h.wantRuns(1, "reviewer/first_sight/running/a")
			},
		},
		{
			// test_runs_awaiting_approval_hold_the_review_until_they_pass
			name: "CI awaiting approval keeps the hold shut",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, heldRun))
				h.step()
				h.at(24 * time.Hour)
				h.wantRuns(1)
				h.gh.quietly(pr(1, checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a")
			},
		},
		{
			// test_ignored_checks_dont_hold_a_review
			name: "ignored checks hold nothing",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green, codecovRed)))
				h.gh.set(pr(2, checks(codecovRed))) // only ignored checks: green, not none
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a")
				h.wantRuns(2, "reviewer/first_sight/running/a")
			},
		},
		{
			// test_held_review_is_polled_until_ci_passes_and_ptal_gets_eyes
			name: "PTAL gets eyes once while held",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				ptal := t0.Add(9 * time.Minute)
				h.gh.restResp["GET /repos/"+repo+"/issues/1/comments"] = &ghcore.Response{Status: 200, Body: commentsJSON(t,
					ghc(5, "bob", "PTAL, fixed it", ptal), ghc(6, owner, "PTAL", ptal),
					ghc(7, "carol", "Looks fine", ptal))}
				h.gh.set(pr(1, head(shaB), checks(pending), human(ptal)))
				h.at(10 * time.Minute)
				h.step()
				want := []string{"POST /repos/" + repo + "/issues/comments/5/reactions"}
				if got := h.gh.writes(); !slices.Equal(got, want) {
					t.Errorf("writes = %q, want %q", got, want)
				}
				h.wantRuns(1, "reviewer/first_sight/succeeded/a")
			},
		},
		{
			// acknowledge_held is auto mode only
			name:  "manual mode skips acks",
			edits: []func(*string, map[string]string){managed("{ default: manual }")},
			run: func(t *testing.T, h *ghHarness) {
				ptal := t0.Add(9 * time.Minute)
				h.gh.restResp["GET /repos/"+repo+"/issues/1/comments"] = &ghcore.Response{Status: 200,
					Body: commentsJSON(t, ghc(5, "bob", "PTAL", ptal))}
				h.gh.set(pr(1, checks(pending), human(ptal)))
				h.at(10 * time.Minute)
				h.step()
				if got := h.gh.writes(); len(got) != 0 {
					t.Errorf("writes in manual mode = %q", got)
				}
			},
		},
		{
			// test_marker_loop_guard, test_unchanged_snapshot_does_nothing
			name: "a marker comment never triggers",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				// The review bumped updated_at; human activity counts no marked comment.
				h.gh.set(pr(1, checks(green), updated(t0.Add(10*time.Minute))))
				h.step()
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a")
			},
		},
		{
			// test_detect_changes_first_sighting: after a restart nothing reruns
			name: "first sight after a restart does not rerun",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				h.Restart()                 // a new process on the same database
				h.gh.listed = map[int]int{} // and a new client: everything is listed as changed
				h.step()
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a")
			},
		},
		{
			// A first deploy or a lost store: an empty database, and the head already has a marked review.
			name: "first sight of a head with a marked review gives a baseline",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.marked[1] = []ghclient.Posted{{Kind: ghclient.PostedReview, ID: 3, State: "COMMENTED", CommitID: shaA,
					Marker: markers.Marker{Agent: "pr-reviewer", Draft: 1, SHA: shaA}}}
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.wantRuns(1)
				if st := h.agentSubject("pr-reviewer", 1); st.LastVersion != shaA {
					t.Errorf("last_head = %q", st.LastVersion)
				}
				h.gh.set(pr(1, head(shaB), checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/new_code/running/b")
			},
		},
		{
			// test_other_pr_without_request_is_untracked, test_request_arriving_later_starts_tracking,
			// test_review_requested_ever_is_sticky, test_comments_and_rerequests_skip_the_gate
			name: "review requested now and ever",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(2, notRequested, checks(green)))
				h.step()
				h.wantRuns(2)
				h.gh.set(pr(2, requested(t0.Add(5*time.Minute)), checks(pending)))
				h.at(5 * time.Minute)
				h.wantRuns(2) // a first request waits for CI
				h.gh.quietly(pr(2, requested(t0.Add(5*time.Minute)), checks(green)))
				h.step()
				h.wantRuns(2, "reviewer/first_request/running/a")
				h.finish(2, "CONTINUE", "")
				// GitHub dropped me from the pending reviewers; requested_ever stays.
				h.gh.set(pr(2, requested(t0.Add(5*time.Minute)), checks(pending), func(p *ghclient.PR) { p.RequestedNow = false }))
				h.step()
				h.wantRuns(2, "reviewer/first_request/succeeded/a")
				// A re-request does not wait for CI.
				h.gh.set(pr(2, requested(t0.Add(30*time.Minute)), checks(pending)))
				h.at(30 * time.Minute)
				h.wantRuns(2, "reviewer/first_request/succeeded/a", "reviewer/requested/running/a")
			},
		},
		{
			// test_team_request_counts_after_teams_refresh, test_team_requests_ignored_when_disabled
			name: "team requests follow review.include_team_requests",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1))
				h.step()
				if o := h.gh.snapOpts[0]; !o.IncludeTeams || len(o.IgnoreChecks) != 0 {
					t.Errorf("snapshot options = %+v", o)
				}
			},
		},
		{
			name:  "team requests off",
			edits: []func(*string, map[string]string){withConfig("review: {", "review: { include_team_requests: false,")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1))
				h.step()
				if h.gh.snapOpts[0].IncludeTeams {
					t.Error("teams included")
				}
			},
		},
		{
			// test_reviewer_outcomes, test_fixer_loop, test_my_pr_reviewer_continue_waits_when_fixer_disabled
			name: "a reviewer CONTINUE hands to the fixer only on my PRs",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.gh.set(pr(2, checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.finish(2, "CONTINUE", "")
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/running/a")
				h.wantRuns(2, "reviewer/first_sight/succeeded/a")
				// A fixer CONTINUE that wrote something hands back to the reviewer; with
				// the head unchanged it runs at once.
				h.finish(1, "CONTINUE", "", h.commented)
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a", "reviewer/next/running/a")
			},
		},
		{
			// test_fixer_push_is_reviewed_once_its_ci_passes, test_follow_up_after_a_push_targets_the_pushed_commit
			name: "the review after a fixer push waits for its CI",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.finish(1, "CONTINUE", "", h.pushed(shaB))
				held := h.agentSubject("pr-reviewer", 1)
				if held.HoldVersion != shaB || held.HoldTrigger != harness.TriggerNext {
					t.Errorf("reviewer hold = %+v", held)
				}
				h.gh.set(pr(1, mine, head(shaB), checks(pending)))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a")
				// The watch's first sight of the pushed head is no new code: the hold keeps its start.
				if st := h.agentSubject("pr-reviewer", 1); !st.HoldSince.Equal(held.HoldSince) || st.HoldTrigger != harness.TriggerNext {
					t.Errorf("hold after the watch saw the push = %+v, was %v", st, held.HoldSince)
				}
				h.gh.quietly(pr(1, mine, head(shaB), checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a", "reviewer/next/running/b")
				// The fixer's own push is no person waking the subject.
				if st := h.agentSubject("pr-fixer", 1); st.Rounds != 1 {
					t.Errorf("fixer rounds = %d", st.Rounds)
				}
			},
		},
		{
			// test_fixer_done_while_a_review_is_held_keeps_the_loop_open,
			// test_ci_failure_runs_fixer_when_enabled
			name: "fixer DONE leaves a held review in place",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				h.gh.set(pr(1, mine, head(shaB), checks(red)))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "ci-rerunner/ci_failed/running/b")
				h.finish(1, "FIX", "the PR broke a test")
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "ci-rerunner/ci_failed/succeeded/b", "fixer/next/running/b")
				h.finish(1, "DONE", "nothing to do")
				if st := h.agentSubject("pr-reviewer", 1); st.HoldVersion != shaB {
					t.Errorf("the held review is gone: %+v", st)
				}
				h.gh.quietly(pr(1, mine, head(shaB), checks(green)))
				h.step()
				h.finish(1, "READY", "")
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "ci-rerunner/ci_failed/succeeded/b", "fixer/next/succeeded/b",
					"reviewer/new_code/succeeded/b")
				if got := h.Pings.Kinds(); !slices.Equal(got, []string{"ready", "ready"}) {
					t.Errorf("pings = %q", got)
				}
			},
		},
		{
			// A flake is rerun without the fixer; a rerun that fails again starts the
			// rerunner again, and once it gives up the fixer looks.
			name: "a rerun that fails again comes back to the rerunner, then the fixer",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				h.gh.set(pr(1, mine, checks(red)))
				h.step()
				h.finish(1, "RERUN", "failed jobs of CI")
				h.gh.set(pr(1, mine, checks(pending)))
				h.step()
				h.gh.set(pr(1, mine, checks(red)))
				h.step()
				h.finish(1, "FIX", "still failing after 3 reruns")
				h.finish(1, "BLOCKED", "CI fails after 3 reruns")
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "ci-rerunner/ci_failed/succeeded/a",
					"ci-rerunner/ci_failed/succeeded/a", "fixer/next/succeeded/a")
				if got := h.Pings.Kinds(); !slices.Equal(got, []string{"ready", "blocked"}) {
					t.Errorf("pings = %q", got)
				}
			},
		},
		{
			// test_fixer_round_cap, test_round_cap_ping, test_person_waking_finished_pr_resets_rounds,
			// test_ci_failure_waking_done_pr_keeps_rounds
			// The shipped fixer has no cap, so this one gets rounds: 5.
			name: "the round cap ends stuck and a person resets it",
			edits: []func(*string, map[string]string){func(_ *string, files map[string]string) {
				files["pr-fixer.md"] = strings.Replace(fixerMD, "stuck: BLOCKED", "rounds: 5\nstuck: BLOCKED", 1)
			}},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				for range 5 {
					h.finish(1, "CONTINUE", "")              // reviewer
					h.finish(1, "CONTINUE", "", h.commented) // fixer
				}
				// Blocked right after the fifth fixer round, with no sixth review.
				if len(h.Pings.Sent()) != 1 || h.Pings.Sent()[0].Kind != "blocked" || !strings.Contains(h.Pings.Sent()[0].Text, "pr-fixer blocked") ||
					!strings.Contains(h.Pings.Sent()[0].Text, "5 of 5 rounds used") {
					t.Fatalf("pings = %+v", h.Pings.Sent())
				}
				n := len(h.runs(1))
				if slices.ContainsFunc(h.runs(1), func(r *core.Run) bool { return r.Status.Active() }) || n != 10 || h.agentSubject("pr-fixer", 1).Rounds != 5 {
					t.Errorf("after the cap: %q, fixer rounds %d", h.summary(1), h.agentSubject("pr-fixer", 1).Rounds)
				}
				// CI failing alone does not reset the rounds: the rerunner's hand-off
				// finds the fixer capped.
				h.gh.set(pr(1, mine, checks(red)))
				h.step()
				h.finish(1, "FIX", "the PR broke a test")
				if got := h.summary(1)[n:]; !slices.Equal(got, []string{"ci-rerunner/ci_failed/succeeded/a"}) {
					t.Errorf("a capped fixer ran on a CI failure: %q", got)
				}
				// A person's comment does.
				h.gh.set(pr(1, mine, checks(red), human(h.Clock.Now())))
				h.step()
				if got := h.summary(1)[n+1:]; !slices.Equal(got, []string{"fixer/human/running/a"}) {
					t.Errorf("after a comment: %q", got)
				}
			},
		},
		{
			// The fixer pushed, then blocked: its ping is about the pushed head, which
			// the watch sees a cycle later.
			name: "a ping of a run that pushed waits for the watch to see the push",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.finish(1, "BLOCKED", "the rest needs a schema change", h.pushed(shaB))
				h.StepNow()
				if len(h.Pings.Sent()) != 0 {
					t.Fatalf("pinged before the push was seen: %+v", h.Pings.Sent())
				}
				h.gh.set(pr(1, mine, head(shaB), checks(pending)))
				h.step()
				if len(h.Pings.Sent()) != 1 || !strings.Contains(h.Pings.Sent()[0].Text, "the rest needs a schema change") {
					t.Errorf("pings = %+v", h.Pings.Sent())
				}
			},
		},
		{
			// DESIGN 4.4: CONTINUE with nothing done becomes BLOCKED
			name: "a hand-off that changed nothing ends stuck",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.finish(1, "CONTINUE", "")
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a")
				if len(h.Pings.Sent()) != 1 || !strings.Contains(h.Pings.Sent()[0].Text, "STATUS CONTINUE changed nothing") {
					t.Errorf("pings = %+v", h.Pings.Sent())
				}
			},
		},
		{
			// test_sweep_dormant_and_wake, test_sweep_skips_untracked_done_and_active
			name: "a held subject goes dormant after 48h and wakes on a change",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(pending)))
				h.step()
				h.at(48*time.Hour + 2*time.Minute)
				if st := h.agentSubject("pr-reviewer", 1); !st.Dormant || st.HoldVersion != shaA {
					t.Errorf("not dormant, or the hold is gone: %+v", st)
				}
				h.gh.set(pr(1, head(shaB), checks(pending)))
				h.step()
				if st := h.agentSubject("pr-reviewer", 1); st.Dormant || st.HoldVersion != shaB {
					t.Errorf("a push did not wake it: %+v", st)
				}
				h.gh.quietly(pr(1, head(shaB), checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/new_code/running/b")
			},
		},
		{
			// test_poll_sweeps_dormant: a dormant hold is still polled, and green CI
			// releases it, as today's held PRs were fetched every cycle.
			name: "a dormant hold is released when CI goes green",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(pending)))
				h.step()
				h.at(72 * time.Hour)
				h.gh.quietly(pr(1, checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a")
				if st := h.agentSubject("pr-reviewer", 1); st.Dormant {
					t.Errorf("still dormant: %+v", st)
				}
			},
		},
		{
			// test_start_ready_respects_per_pr_lock_and_cap, test_enqueue_dedupes_queued_same_kind,
			// test_change_during_run_sets_dirty_and_reruns
			name: "one active run per subject, queued once",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.gh.set(pr(1, mine, checks(green), human(h.Clock.Now())))
				h.step()
				h.gh.set(pr(1, mine, checks(green), human(h.Clock.Now())))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a", "fixer/human/queued/a")
				h.finish(1, "READY", "")
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/human/running/a")
			},
		},
		{
			name:  "the global cap",
			edits: []func(*string, map[string]string){withConfig("agent_jobs: 8", "agent_jobs: 2")},
			run: func(t *testing.T, h *ghHarness) {
				for n := 1; n <= 3; n++ {
					h.gh.set(pr(n, checks(green)))
				}
				h.step()
				h.wantRuns(3, "reviewer/first_sight/queued/a")
				h.finish(1, "READY", "")
				h.wantRuns(3, "reviewer/first_sight/running/a")
			},
		},
		{
			// test_pause_blocks_starting_not_enqueuing
			name: "pause stops new runs, not queueing",
			run: func(t *testing.T, h *ghHarness) {
				h.Store().SetPaused(h.Ctx, true, t0)
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.step()
				h.wantRuns(1, "reviewer/first_sight/queued/a")
				h.Store().SetPaused(h.Ctx, false, t0)
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a")
			},
		},
		{
			name: "a run past its timeout is canceled and fails",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				id := h.runs(1)[0].ID
				h.Clock.Advance(time.Hour + harness.TimeoutGrace + time.Second)
				h.StepNow()
				r, _ := h.Store().GetRun(h.Ctx, id)
				if r.Status != core.RunFailed || !strings.Contains(r.Error, "timed out") || !slices.Contains(h.Launcher.Canceled, id) {
					t.Errorf("run = %+v, canceled %v", r, h.Launcher.Canceled)
				}
				if !slices.Contains(h.Alerts.Kinds(), "run_failed") {
					t.Errorf("alerts = %q", h.Alerts.Kinds())
				}
			},
		},
		{
			// test_collect_missing_result_is_failure_and_alerts_on_repeats
			name: "a missing or unknown result line fails the run with an alert",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.gh.set(pr(2, checks(green)))
				h.gh.set(pr(3, checks(green)))
				h.step()
				h.finish(1, "", "")
				h.finish(2, "MAYBE", "")
				h.Launcher.Phases[h.running(3).ID] = core.JobFailed // and no result file at all
				h.StepNow()
				for n, want := range map[int]string{1: "no VERDICT line", 2: "MAYBE is not one of", 3: "without writing"} {
					if r := h.runs(n)[0]; r.Status != core.RunFailed || !strings.Contains(r.Error, want) {
						t.Errorf("#%d: %s %q", n, r.Status, r.Error)
					}
				}
				if got := h.Alerts.Kinds(); len(got) != 3 {
					t.Errorf("alerts = %q", got)
				}
				if len(h.Launcher.Cleaned) != 3 {
					t.Errorf("cleaned up %v", h.Launcher.Cleaned)
				}
			},
		},
		{
			// test_reconcile_after_restart
			name: "startup adopts or finishes runs a crash left",
			run: func(t *testing.T, h *ghHarness) {
				h.Store().PutSubject(h.Ctx, pr(1, mine, checks(green)), t0)
				h.Store().PutSubject(h.Ctx, pr(3, checks(green)), t0)
				mk := func(n int, s core.RunStatus) *core.Run {
					r := &core.Run{Agent: "pr-reviewer", Subject: key(n), Trigger: "first_sight",
						Version: shaA, Status: s, AgentsConfigMap: "agents-1", CreatedAt: t0, StartedAt: t0}
					if err := h.Store().CreateRun(h.Ctx, r); err != nil {
						t.Fatal(err)
					}
					return r
				}
				adopted, gone, done := mk(3, core.RunQueued), mk(2, core.RunRunning), mk(1, core.RunRunning)
				h.Launcher.Jobs = map[int64]core.JobPhase{adopted.ID: core.JobRunning, done.ID: core.JobSucceeded}
				h.WriteResult(done.ID, core.RunResult{EndState: "CONTINUE", CostUSD: 1})
				if err := h.Start(); err != nil {
					t.Fatal(err)
				}
				// A queued run with a Job stays queued: its launch adopts the Job and
				// gives it a token api-proxy knows.
				for r, want := range map[*core.Run]core.RunStatus{adopted: core.RunQueued, gone: core.RunFailed, done: core.RunSucceeded} {
					if got, _ := h.Store().GetRun(h.Ctx, r.ID); got.Status != want {
						t.Errorf("run %d = %s, want %s (%s)", r.ID, got.Status, want, got.Error)
					}
				}
				// The finished run's end was carried out: the fixer is queued.
				if got := h.summary(1); !slices.Contains(got, "fixer/next/queued/a") {
					t.Errorf("runs = %q", got)
				}
				_, isAdopted := h.Launcher.Active[adopted.ID]
				_, isGone := h.Launcher.Active[gone.ID]
				if !isAdopted || isGone || h.Launcher.Active[adopted.ID] != adopted.Subject || h.Agents.Pruned != 1 {
					t.Errorf("reconcile active = %v, pruned %d", h.Launcher.Active, h.Agents.Pruned)
				}
				h.StepNow()
				if got, _ := h.Store().GetRun(h.Ctx, adopted.ID); got.Status != core.RunRunning || got.TokenHash == "" {
					t.Errorf("adopted run after a step = %+v", got)
				}
			},
		},
		{
			// test_ready_ping_right_after_review_when_green, test_blocked_ping_once_per_head
			name: "a ping goes once per head",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				// A draft toggle reviews the same head again: no second ping.
				h.gh.set(pr(1, mine, checks(green), func(p *ghclient.PR) { p.Draft = true }))
				h.step()
				h.finish(1, "READY", "")
				if got := h.Pings.Kinds(); !slices.Equal(got, []string{"ready"}) {
					t.Errorf("pings = %q", got)
				}
				a := h.Pings.Sent()[0]
				if !strings.Contains(a.Text, "Ready to merge: inference-sim#1 Fix it") || a.URL != "https://github.com/"+repo+"/pull/1" {
					t.Errorf("ping = %+v", a)
				}
			},
		},
		{
			// test_ready_ping_waits_for_green_ci_and_fires_once, test_no_ready_ping_with_a_conflict_or_for_others
			name: "the ready ping waits for green CI and no conflict",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(pending), requested(t0.Add(time.Minute))))
				h.gh.set(pr(2, mine, checks(green), mergeable("CONFLICTING")))
				h.gh.set(pr(3, checks(green)))
				h.step()
				h.finish(2, "READY", "")
				h.finish(3, "READY", "")
				h.gh.set(pr(1, mine, checks(pending), requested(t0.Add(3*time.Minute))))
				h.step() // a request skips the hold
				h.finish(1, "READY", "")
				if len(h.Pings.Sent()) != 0 {
					t.Fatalf("pings before green = %+v", h.Pings.Sent())
				}
				h.gh.quietly(pr(1, mine, checks(green), requested(t0.Add(3*time.Minute))))
				h.step()
				if got := h.Pings.Kinds(); !slices.Equal(got, []string{"ready"}) || *h.Pings.Sent()[0].Subject != key(1) {
					t.Errorf("pings = %+v", h.Pings.Sent())
				}
			},
		},
		{
			// test_blocked_and_rejected_pings
			name: "rejected pings say why",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "REJECT", "duplicate of #3")
				if len(h.Pings.Sent()) != 1 || !strings.Contains(h.Pings.Sent()[0].Text, "recommends rejecting inference-sim#1 Fix it: duplicate of #3") {
					t.Errorf("pings = %+v", h.Pings.Sent())
				}
			},
		},
		{
			// test_blocked_and_rejected_pings, test_blocked_ping_once_per_head: a
			// comment wakes a blocked PR and the fixer blocks again on the same head,
			// one ping; a new head that blocks pings again.
			name: "blocked pings say why, once per head",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.finish(1, "BLOCKED", "ambiguous conflict")
				if len(h.Pings.Sent()) != 1 || !strings.Contains(h.Pings.Sent()[0].Text, "pr-fixer blocked on inference-sim#1 Fix it: ambiguous conflict") {
					t.Fatalf("pings = %+v", h.Pings.Sent())
				}
				h.gh.set(pr(1, mine, checks(green), human(h.Clock.Now())))
				h.step()
				h.finish(1, "BLOCKED", "ambiguous conflict again")
				if len(h.Pings.Sent()) != 1 {
					t.Errorf("blocked twice on one head: %+v", h.Pings.Sent())
				}
				h.gh.set(pr(1, mine, head(shaB), checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				h.finish(1, "BLOCKED", "new")
				if len(h.Pings.Sent()) != 2 || !strings.Contains(h.Pings.Sent()[1].Text, ": new.") {
					t.Errorf("pings = %+v", h.Pings.Sent())
				}
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a", "fixer/human/succeeded/a",
					"reviewer/new_code/succeeded/b", "fixer/next/succeeded/b")
			},
		},
		{
			// test_push_during_a_run_holds_the_follow_up
			name: "a push during a run holds its review for CI",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.gh.set(pr(1, head(shaB), checks(pending)))
				h.step()
				pushedAt := h.Clock.Now()
				if st := h.agentSubject("pr-reviewer", 1); st.HoldVersion != shaB || !st.HoldSince.Equal(pushedAt) {
					t.Errorf("hold during the run = %+v", st)
				}
				h.finish(1, "CONTINUE", "")
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a")
				h.gh.quietly(pr(1, head(shaB), checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "reviewer/new_code/running/b")
			},
		},
		{
			// test_dirty_failed_run_still_reruns
			name: "a change during a run that fails still runs",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.gh.set(pr(1, checks(green), human(h.Clock.Now())))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a", "reviewer/human/queued/a")
				h.Launcher.Phases[h.running(1).ID] = core.JobFailed
				h.StepNow()
				h.wantRuns(1, "reviewer/first_sight/failed/a", "reviewer/human/running/a")
			},
		},
		{
			name: "a mention of me wakes a READY review; another comment does not",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				h.gh.set(pr(1, checks(green), human(h.Clock.Now())))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a")
				h.Clock.Advance(time.Minute)
				now := h.Clock.Now()
				h.gh.set(pr(1, checks(green), human(now), mentioned(now)))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "reviewer/mentioned/running/a")
			},
		},
		{
			// test_sweep_skips_untracked_done_and_active
			name: "dormancy skips subjects with an active run, untracked, and closed",
			run: func(t *testing.T, h *ghHarness) {
				h.Store().SetPaused(h.Ctx, true, t0)
				h.gh.set(pr(1, mine, checks(pending)))
				h.gh.set(pr(2, notRequested, checks(pending)))
				h.gh.set(pr(3, checks(pending), state("closed")))
				h.step()
				h.gh.set(pr(1, mine, checks(pending), human(h.Clock.Now()))) // the fixer is queued
				h.step()
				h.at(5 * 24 * time.Hour)
				h.wantRuns(1, "fixer/human/queued/a")
				for _, n := range []int{1, 2, 3} {
					if st := h.agentSubject("pr-reviewer", n); st.Dormant {
						t.Errorf("#%d went dormant: %+v", n, st)
					}
				}
				if st := h.agentSubject("pr-reviewer", 1); st.HoldVersion != shaA {
					t.Errorf("#1 lost its hold: %+v", st)
				}
			},
		},
		{
			// test_ping_sends_outside_quiet_hours_and_holds_inside: held until they end
			name: "quiet hours hold pings until they end",
			run: func(t *testing.T, h *ghHarness) {
				h.Clock.Advance(11 * time.Hour) // 21:00 in New York
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				h.at(21*time.Hour + 30*time.Minute) // 07:30
				if len(h.Pings.Sent()) != 0 {
					t.Fatalf("ping in quiet hours: %+v", h.Pings.Sent())
				}
				h.at(22*time.Hour + time.Minute) // 08:01
				if got := h.Pings.Kinds(); !slices.Equal(got, []string{"ready"}) {
					t.Errorf("pings = %q", got)
				}
			},
		},
		{
			// reviewing.dismiss_stale_approvals
			name: "a non-READY review of a newer head dismisses Jingles' older approvals",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.marked[1] = []ghclient.Posted{
					{Kind: ghclient.PostedReview, ID: 77, State: "APPROVED", CommitID: shaA, Marker: markers.Marker{Agent: "pr-reviewer", Run: 1, Call: 1, SHA: shaA}},
					{Kind: ghclient.PostedReview, ID: 78, State: "DISMISSED", CommitID: shaA, Marker: markers.Marker{Agent: "pr-reviewer", Run: 1, Call: 2, SHA: shaA}},
				}
				h.gh.set(pr(1, head(shaB), checks(green)))
				h.gh.set(pr(2, head(shaB), checks(green)))
				h.gh.marked[2] = h.gh.marked[1]
				h.step()
				h.finish(2, "READY", "") // READY takes nothing back
				r := h.finish(1, "CONTINUE", "")
				want := []string{"PUT /repos/" + repo + "/pulls/1/reviews/77/dismissals"}
				if got := h.gh.writes(); !slices.Equal(got, want) {
					t.Fatalf("writes = %q", got)
				}
				var body map[string]string
				json.Unmarshal(h.gh.rest[len(h.gh.rest)-1].Body, &body)
				m, ok := markers.TrailingMarker(body["message"])
				if !ok || m.Agent != "pr-reviewer" || m.Run != r.ID || m.SHA != shaB || !strings.HasPrefix(body["message"], "A newer commit (bbbbbbb)") {
					t.Errorf("message = %q", body["message"])
				}
				audit, _ := h.Store().RunAudit(h.Ctx, r.ID)
				if len(audit) != 1 || audit[0].Action != "pr.review.dismiss" || audit[0].Outcome != core.AuditOK || audit[0].Marker != m.String() {
					t.Errorf("audit = %+v", audit)
				}
			},
		},
		{
			name: "an end action waits while its adapter is down",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.marked[1] = []ghclient.Posted{{Kind: ghclient.PostedReview, ID: 77, State: "APPROVED", CommitID: shaA, Marker: markers.Marker{Agent: "pr-reviewer", Run: 1, Call: 1, SHA: shaA}}}
				h.gh.set(pr(1, head(shaB), checks(green)))
				h.step()
				h.SetDown("github", true)
				r := h.finish(1, "CONTINUE", "")
				h.step()
				if got := h.gh.writes(); r.Status != core.RunSucceeded || len(got) != 0 {
					t.Fatalf("while down: run %s, writes %q", r.Status, got)
				}
				var outages int
				for _, a := range h.Alerts.Sent() {
					if a.Kind == "adapter-github" {
						outages++
					}
				}
				if outages != 1 {
					t.Errorf("outage alerts = %d of %+v", outages, h.Alerts.Sent())
				}
				h.SetDown("github", false)
				h.step()
				want := []string{"PUT /repos/" + repo + "/pulls/1/reviews/77/dismissals"}
				if got := h.gh.writes(); !slices.Equal(got, want) {
					t.Errorf("writes once it is back = %q", got)
				}
			},
		},
		{
			name:  "manual mode dismisses nothing",
			edits: []func(*string, map[string]string){managed("{ default: manual }")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.marked[1] = []ghclient.Posted{{ID: 77, State: "APPROVED", CommitID: shaA, Marker: markers.Marker{Agent: "pr-reviewer", Run: 1, SHA: shaA}}}
				h.gh.set(pr(1, head(shaB), checks(green)))
				h.step()
				h.finish(1, "CONTINUE", "")
				if got := h.gh.writes(); len(got) != 0 {
					t.Errorf("writes = %q", got)
				}
			},
		},
		{
			// test_closing_drops_the_hold, test_closed_moves_to_done_and_reopen_wakes
			name: "closing drops the hold and reopening wakes it",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(pending)))
				h.step()
				h.gh.set(pr(1, checks(green), state("closed")))
				h.step()
				if st := h.agentSubject("pr-reviewer", 1); !st.HoldSince.IsZero() {
					t.Errorf("hold kept on a closed PR: %+v", st)
				}
				h.wantRuns(1)
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/new_code/running/a")
			},
		},
		{
			// test_one_pr_error_alerts_and_continues
			name: "a failed snapshot alerts, is listed again, and spares the others",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.snapErr[1] = errors.New("boom")
				h.gh.set(pr(1, checks(green)))
				h.gh.set(pr(2, checks(green)))
				h.step()
				h.wantRuns(2, "reviewer/first_sight/running/a")
				if !slices.Contains(h.gh.rechecks, ghclient.RefOf(key(1))) || !slices.Contains(h.Alerts.Kinds(), "github") {
					t.Errorf("rechecks %v, alerts %q", h.gh.rechecks, h.Alerts.Kinds())
				}
				delete(h.gh.snapErr, 1)
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a")
			},
		},
		{
			name: "a watch that fails after its listing looks at the changes again",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.closedErr = errors.New("boom")
				h.gh.setIssue(issue(5))
				h.step()
				h.wantRuns(5)
				if !slices.Contains(h.gh.rechecks, ghclient.RefOf(key(5))) {
					t.Errorf("rechecks = %v", h.gh.rechecks)
				}
				h.gh.closedErr = nil
				h.step()
				h.wantRuns(5, "issue-reviewer/first_sight/running/-")
			},
		},
		{
			// test_mergeable_unknown_keeps_last_known_value
			name: "a conflict that flickers through UNKNOWN wakes the fixer once",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, mine, checks(green)))
				h.step()
				h.finish(1, "READY", "")
				h.gh.set(pr(1, mine, checks(green), mergeable("CONFLICTING")))
				h.step()
				h.finish(1, "DONE", "")
				h.gh.set(pr(1, mine, checks(green), mergeable("UNKNOWN")))
				h.step()
				if m := h.mergeable(1); m != "CONFLICTING" {
					t.Errorf("mergeable = %q, want the last known value", m)
				}
				h.gh.set(pr(1, mine, checks(green), mergeable("CONFLICTING")))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/conflict/succeeded/a")
				// A new head starts unknown.
				h.gh.set(pr(1, mine, head(shaB), checks(pending), mergeable("UNKNOWN")))
				h.step()
				if m := h.mergeable(1); m != "UNKNOWN" {
					t.Errorf("mergeable on a new head = %q", m)
				}
			},
		},
		{
			// test_auth_error_alerts_and_other_repos_continue,
			// test_failing_repo_does_not_stop_other_repos_or_sweep
			name:  "a repo whose listing fails alerts and spares the other repos",
			edits: []func(*string, map[string]string){withConfig("scope: [inference-sim/inference-sim]", "scope: [inference-sim/other, inference-sim/inference-sim]")},
			run: func(t *testing.T, h *ghHarness) {
				h.gh.listErr["inference-sim/other"] = &ghclient.StatusError{Method: "GET", Path: "/repos/inference-sim/other/pulls", Status: 403}
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.wantRuns(1, "reviewer/first_sight/running/a")
				if !slices.Contains(h.Alerts.Kinds(), "github_auth") {
					t.Errorf("alerts = %q", h.Alerts.Kinds())
				}
			},
		},
		{
			name: "a gate that says no queues nothing; one that fails keeps the change",
			edits: []func(*string, map[string]string){func(_ *string, files map[string]string) {
				files["pr-reviewer.md"] = strings.Replace(reviewerMD, "result_line: VERDICT", "gate: needs-review.md\nresult_line: VERDICT", 1)
				files["needs-review.md"] = "Review only real changes."
			}},
			run: func(t *testing.T, h *ghHarness) {
				h.Gate.Yes = false
				h.gh.set(pr(1, checks(green)))
				h.step()
				h.wantRuns(1)
				h.Gate.Yes, h.Gate.Err = true, errors.New("LiteLLM down")
				h.gh.set(pr(2, checks(green)))
				h.step()
				h.wantRuns(2)
				h.Gate.Err = nil
				h.step()
				h.wantRuns(2, "reviewer/first_sight/running/a")
				if !slices.Contains(h.Alerts.Kinds(), "llm") {
					t.Errorf("alerts = %q", h.Alerts.Kinds())
				}
			},
		},
		{
			name: "the run context has the grant, posting mode, last head, and a crashed run's calls",
			run: func(t *testing.T, h *ghHarness) {
				h.gh.set(pr(1, checks(green)))
				h.step()
				first := h.running(1)
				h.audit(first, &core.AuditEntry{Action: "pr.review", Method: "POST", Path: "/github/x", Outcome: core.AuditUnknown})
				h.WriteResult(first.ID, core.RunResult{Error: "claude was killed"})
				h.Launcher.Phases[first.ID] = core.JobFailed
				h.StepNow()
				h.gh.set(pr(1, checks(green), requested(h.Clock.Now())))
				h.step()
				second := h.running(1)
				var rc core.RunContext
				b, err := os.ReadFile(filepath.Join(h.RunDir(second.ID), core.RunContextFile))
				if err != nil {
					t.Fatal(err)
				}
				json.Unmarshal(b, &rc)
				if rc.RunID != second.ID || rc.Trigger != "requested" || rc.Version != shaA || rc.Vars["posting"] != "auto" ||
					!strings.Contains(rc.Grant, "pr.review (at most 1 per run)") || len(rc.Earlier) != 1 || rc.Earlier[0].RunID != first.ID {
					t.Errorf("run context = %+v", rc)
				}
				h.finish(1, "READY", "")
				h.gh.set(pr(1, checks(green), requested(h.Clock.Now())))
				h.step()
				b, _ = os.ReadFile(filepath.Join(h.RunDir(h.running(1).ID), core.RunContextFile))
				rc = core.RunContext{}
				json.Unmarshal(b, &rc)
				if rc.LastVersion != shaA || len(rc.Earlier) != 0 {
					t.Errorf("third run context = %+v", rc)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, newHarness(t, tc.edits...))
		})
	}
}

type ghComment struct {
	ID        int64             `json:"id"`
	User      map[string]string `json:"user"`
	Body      string            `json:"body"`
	CreatedAt time.Time         `json:"created_at"`
}

func ghc(id int64, login, body string, at time.Time) ghComment {
	return ghComment{ID: id, User: map[string]string{"login": login, "type": "User"}, Body: body, CreatedAt: at}
}

func commentsJSON(t *testing.T, cs ...ghComment) []byte {
	t.Helper()
	b, err := json.Marshal(cs)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Two connections of the GitHub adapter are both watched, each on its own repos,
// and the same PR number on each is two subjects, each seen only by the agents
// on its connection.
func TestTwoGitHubConnections(t *testing.T) {
	const other = "jgchn/jingles"
	h := newHarness(t, func(cfg *string, files map[string]string) {
		*cfg = strings.Replace(*cfg, "llm:", `  github-jgchn:
    adapter: github
    repos: [`+other+`]
agents:
  jgchn-reviewer:
    github-jgchn: { read: [] }
llm:`, 1)
		md := strings.Replace(reviewerMD, "name: pr-reviewer", "name: jgchn-reviewer", 1)
		files["jgchn-reviewer.md"] = strings.Replace(md, "connection: github\n", "connection: github-jgchn\n", 1)
	})
	h.fakes["github-jgchn"] = newFakeGitHub()
	h.gh.set(pr(1, checks(green)))
	theirs := pr(1, checks(green), head(shaB))
	theirs.Origin, theirs.Repo = "github-jgchn", other
	h.fakes["github-jgchn"].set(theirs)
	h.step()

	h.wantRuns(1, "reviewer/first_sight/running/a")
	runs, err := h.Store().SubjectRuns(h.Ctx, ghclient.Key("github-jgchn", ghcore.KindPR, other, 1), "", 10)
	if err != nil || len(runs) != 1 || runs[0].Agent != "jgchn-reviewer" || runs[0].Version != shaB {
		t.Fatalf("runs on the github-jgchn PR = %v, %v", runs, err)
	}
}
