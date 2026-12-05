package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
)

func TestRenderGrant(t *testing.T) {
	h := newHarness(t)
	got := RenderGrant(h.cfg, "pr-fixer", "github")
	for _, want := range []string{"Subjects: subject.author == me", "Repos: inference-sim/inference-sim", "pr.push (at most 20 per run)"} {
		if !strings.Contains(got, want) {
			t.Errorf("grant lacks %q:\n%s", want, got)
		}
	}
	if got := RenderGrant(h.cfg, "nobody", "github"); !strings.Contains(got, "No grant") {
		t.Errorf("no grant = %q", got)
	}
}

type liveSnapshots struct{ reads int }

func (l *liveSnapshots) Snapshot(_ context.Context, _ core.SubjectKind, k github.Ref, _ github.SnapshotOptions) (core.Snapshot, error) {
	l.reads++
	return pr(k.Number, head(shaC)), nil
}

func (l *liveSnapshots) CI(context.Context, github.Ref, []string) (github.CI, error) {
	return github.CI{State: github.CISuccess}, nil
}

func TestSnapshotsServeTheWatchsSnapshot(t *testing.T) {
	h := newHarness(t)
	live := &liveSnapshots{}
	s := &Snapshots{Store: h.st, GitHub: live, Config: h.deps.Config}
	h.st.PutSubject(h.ctx, pr(1), t0)
	if snap, err := s.Subject(h.ctx, core.KindPR, key(1)); err != nil || snap.Version() != shaA || live.reads != 0 {
		t.Errorf("stored subject = %v, %v (%d live reads)", snap, err, live.reads)
	}
	if snap, err := s.Subject(h.ctx, core.KindPR, key(2)); err != nil || snap.Version() != shaC || live.reads != 1 {
		t.Errorf("unseen subject = %v, %v", snap, err)
	}
	// A stored snapshot of another kind is not the subject asked for.
	if _, err := s.Subject(h.ctx, core.KindIssue, key(1)); err != nil || live.reads != 2 {
		t.Errorf("kind mismatch read live %d times, %v", live.reads, err)
	}
}
