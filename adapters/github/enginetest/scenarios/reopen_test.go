package scenarios

import (
	"context"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/enginetest/shipped"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/githubtest"
	"github.com/jgchn/jingles/engine/harness"
)

// The engine, the store, the wire, and the adapter with a real client, over a
// fake GitHub, as production polls PRs: a settled PR is snapshotted once, not
// every cycle nor again after a reopen, mine included, and a PR closed before
// the watch's window is never snapshotted although a bulk edit touched it.
// Mine is still polled for a base that moves it into a conflict.
func TestPRPollsSnapshotOnlyWhatMoved(t *testing.T) {
	clock := core.NewFakeClock(t0)
	var at time.Time // when set, the fake's time instead of the clock's
	fake := githubtest.New(githubtest.Options{Repo: repo, Owner: owner, Now: func() time.Time {
		if !at.IsZero() {
			return at
		}
		return clock.Now()
	}})
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	mine := []int{fake.AddPR(owner, "Mine", "", "mine-1"), fake.AddPR(owner, "Mine too", "", "mine-2")}
	theirs := fake.AddPR("alice", "Theirs", "", "theirs")
	at = t0.Add(-2 * 24 * time.Hour)
	recent := fake.AddPR("bob", "Closed this week", "", "recent")
	fake.Close(recent)
	at = t0.Add(-60 * 24 * time.Hour)
	old := fake.AddPR("carol", "Closed long ago", "", "old")
	fake.Close(old)
	at = t0.Add(-24 * time.Hour) // a bulk edit, such as a label sweep, touches it
	fake.Change(old, func(*githubtest.Subject) {})
	at = time.Time{}

	cfg := func(ignore string) string {
		return string(shipped.Config(t, strings.Replace(testConfigYAML, "codecov/patch", ignore, 1)))
	}
	opens := 0
	h := harness.New(t, harness.Options{
		Infos: []adapter.Info{ghadapter.Info(nil)}, ConfigYAML: cfg("codecov/patch"), Clock: clock,
		Files: map[string]string{"pr-branch-cleanup.md": agentFile("pr-branch-cleanup.md"), "branch_cleanup.py": agentFile("branch_cleanup.py")},
		// Each open is a fresh client, as after an adapter restart or a reopen.
		Open: func(_ context.Context, _ string, c adapter.Connection) (any, error) {
			opens++
			client, err := ghclient.New(ghclient.Options{Owner: owner, BaseURL: srv.URL, Tokens: ghclient.Tokens{Read: "r"}, Clock: clock})
			if err != nil {
				return nil, err
			}
			return ghadapter.New(c, client, ghadapter.Deps{Clock: clock})
		},
	})

	// snapshots steps once and returns the PRs it fully snapshotted (their
	// reviews read), and the pulls it read.
	reviews := regexp.MustCompile(`/pulls/(\d+)/reviews$`)
	pull := regexp.MustCompile(`/pulls/(\d+)$`)
	seen := 0
	snapshots := func() (full, pulls []int) {
		t.Helper()
		h.Step()
		calls := fake.Calls()
		for _, c := range calls[seen:] {
			if m := reviews.FindStringSubmatch(c.Path); m != nil {
				n, _ := strconv.Atoi(m[1])
				full = append(full, n)
			} else if m := pull.FindStringSubmatch(c.Path); m != nil {
				n, _ := strconv.Atoi(m[1])
				pulls = append(pulls, n)
			}
		}
		seen = len(calls)
		slices.Sort(full)
		slices.Sort(pulls)
		return full, pulls
	}

	if full, _ := snapshots(); !slices.Equal(full, []int{mine[0], mine[1], theirs, recent}) {
		t.Errorf("first poll snapshotted %v, want %v", full, []int{mine[0], mine[1], theirs, recent})
	}
	if full, pulls := snapshots(); len(full) > 0 || !slices.Equal(pulls, mine) {
		t.Errorf("a poll with nothing changed snapshotted %v and read pulls %v; want none, and my PRs' pulls %v", full, pulls, mine)
	}

	// A reopen: a fresh client, seeded from the store over the wire.
	if err := h.SetConfig(cfg("lint")); err != nil {
		t.Fatal(err)
	}
	h.Discover()
	if full, _ := snapshots(); opens != 2 || len(full) > 0 {
		t.Errorf("after reopen %d, the first poll snapshotted %v, want none", opens, full)
	}

	// mine[1]'s base moves into a conflict, which leaves its updated_at.
	fake.SetConflicting(mine[1], true)
	if full, _ := snapshots(); !slices.Equal(full, []int{mine[1]}) {
		t.Errorf("after the conflict, the poll snapshotted %v, want [%d]", full, mine[1])
	}
	snap, err := h.Store().GetSubject(h.Ctx, key(mine[1]))
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.CEL()["mergeable"]; got != "CONFLICTING" {
		t.Errorf("stored mergeable = %v, want CONFLICTING", got)
	}
}
