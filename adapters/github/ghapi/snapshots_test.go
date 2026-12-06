package ghapi

import (
	"context"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

type liveSnapshots struct{ reads int }

func (l *liveSnapshots) Snapshot(_ context.Context, _ core.SubjectKind, k ghclient.Ref, _ ghclient.SnapshotOptions) (core.Snapshot, error) {
	l.reads++
	return &ghclient.PR{Repo: k.Repo, Number: k.Number, State: "open", HeadSHA: "live"}, nil
}

func (l *liveSnapshots) CI(context.Context, ghclient.Ref, []string) (ghclient.CI, error) {
	return ghclient.CI{State: ghclient.CISuccess}, nil
}

func TestSnapshotsServeTheWatchsSnapshot(t *testing.T) {
	ctx := context.Background()
	host := adaptertest.NewHost()
	live := &liveSnapshots{}
	s := &StoredSnapshots{Host: host, GitHub: live}
	key := func(n int) core.SubjectKey { return ghclient.Key("github", ghcore.KindPR, "o/r", n) }
	host.AddSubject(&ghclient.PR{Repo: "o/r", Number: 1, State: "open", HeadSHA: "stored"})
	if snap, err := s.Subject(ctx, ghcore.KindPR, key(1)); err != nil || snap.Version() != "stored" || live.reads != 0 {
		t.Errorf("stored subject = %v, %v (%d live reads)", snap, err, live.reads)
	}
	if snap, err := s.Subject(ctx, ghcore.KindPR, key(2)); err != nil || snap.Version() != "live" || live.reads != 1 {
		t.Errorf("unseen subject = %v, %v", snap, err)
	}
	// A stored snapshot of another kind is not the subject asked for.
	if _, err := s.Subject(ctx, ghcore.KindIssue, key(1)); err != nil || live.reads != 2 {
		t.Errorf("kind mismatch read live %d times, %v", live.reads, err)
	}
}
