package ghapi

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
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
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	live := &liveSnapshots{}
	s := &StoredSnapshots{Store: st, GitHub: live, Config: func() *config.Config { return &config.Config{} }}
	key := func(n int) core.SubjectKey { return ghclient.Key("github", core.KindPR, "o/r", n) }
	st.PutSubject(ctx, &ghclient.PR{Repo: "o/r", Number: 1, State: "open", HeadSHA: "stored"}, time.Now())
	if snap, err := s.Subject(ctx, core.KindPR, key(1)); err != nil || snap.Version() != "stored" || live.reads != 0 {
		t.Errorf("stored subject = %v, %v (%d live reads)", snap, err, live.reads)
	}
	if snap, err := s.Subject(ctx, core.KindPR, key(2)); err != nil || snap.Version() != "live" || live.reads != 1 {
		t.Errorf("unseen subject = %v, %v", snap, err)
	}
	// A stored snapshot of another kind is not the subject asked for.
	if _, err := s.Subject(ctx, core.KindIssue, key(1)); err != nil || live.reads != 2 {
		t.Errorf("kind mismatch read live %d times, %v", live.reads, err)
	}
}
