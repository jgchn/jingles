package github

import (
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	ghclient "github.com/jgchn/jingles/adapters/github/client"
)

// An open issue of mine moves to a new recheck slot once per recheck_every, at
// its own offset; anyone else's, a closed one, and one with no recheck_every
// have none.
func TestRecheckSlot(t *testing.T) {
	clock := core.NewFakeClock(time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC))
	c := adapter.Connection{Name: "github", Owner: "jgchn", Values: map[string]any{
		"issues": map[string]any{"recheck_every": 24 * time.Hour},
	}}
	src, err := NewSource(nil, c, clock)
	if err != nil {
		t.Fatal(err)
	}
	mine := func(n int) *ghclient.Issue {
		return &ghclient.Issue{Origin: "github", Repo: "o/r", Number: n, AuthorLogin: "JGChn", State: "open"}
	}
	var moves int
	first, last := src.recheckSlot(mine(1)), src.recheckSlot(mine(1))
	for range 24 * 4 {
		clock.Advance(15 * time.Minute)
		if s := src.recheckSlot(mine(1)); s != last {
			moves, last = moves+1, s
		}
	}
	if first == 0 || moves != 1 || last != first+1 {
		t.Errorf("over a day: slot %d to %d in %d moves, want one move up by one", first, last, moves)
	}

	// Offsets differ, so my issues move in different hours of the day.
	hours := map[int]bool{}
	for h := range 24 {
		for n := 2; n < 22; n++ {
			before := src.recheckSlot(mine(n))
			clock.Advance(time.Hour)
			if src.recheckSlot(mine(n)) != before {
				hours[h] = true
			}
			clock.Advance(-time.Hour)
		}
		clock.Advance(time.Hour)
	}
	if len(hours) < 2 {
		t.Errorf("20 issues moved in %d hour(s) of a day, want them spread", len(hours))
	}

	theirs, closed := mine(1), mine(1)
	theirs.AuthorLogin, closed.State = "frank", "closed"
	for name, is := range map[string]*ghclient.Issue{"someone else's": theirs, "closed": closed} {
		if s := src.recheckSlot(is); s != 0 {
			t.Errorf("%s issue: slot %d, want 0", name, s)
		}
	}
	src.values = map[string]any{}
	if s := src.recheckSlot(mine(1)); s != 0 {
		t.Errorf("no recheck_every: slot %d, want 0", s)
	}
}
