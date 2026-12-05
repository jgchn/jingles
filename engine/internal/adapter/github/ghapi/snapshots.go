package ghapi

import (
	"context"
	"errors"

	ghadapter "github.com/jgchn/jingles/engine/internal/adapter/github"
	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

// SnapshotSource is the live snapshot reads api-proxy falls back to;
// *ghclient.Client is one.
type SnapshotSource interface {
	Snapshot(ctx context.Context, kind core.SubjectKind, ref ghclient.Ref, opts ghclient.SnapshotOptions) (core.Snapshot, error)
	CI(ctx context.Context, ref ghclient.Ref, ignoreChecks []string) (ghclient.CI, error)
}

// StoredSnapshots implements Snapshots: the subject as the watch last stored it,
// or a live read when the watch has not seen it, and CI read live, since scopes
// such as when-green must see the head as it is now.
type StoredSnapshots struct {
	Store  *store.Store
	GitHub SnapshotSource
	Config func() *config.Config
}

var _ Snapshots = (*StoredSnapshots)(nil)

func (s *StoredSnapshots) Subject(ctx context.Context, kind core.SubjectKind, key core.SubjectKey) (core.Snapshot, error) {
	snap, err := s.Store.GetSubject(ctx, key)
	if err == nil && snap.Key().Kind == kind {
		return snap, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	set, _ := ghadapter.DecodeFileSettings(s.Config().Settings(key.Origin)) // checked at load
	return s.GitHub.Snapshot(ctx, kind, ghclient.RefOf(key), ghclient.SnapshotOptions{IncludeTeams: set.Review.IncludeTeamRequests})
}

func (s *StoredSnapshots) CI(ctx context.Context, key core.SubjectKey, ignoreChecks []string) (ghclient.CI, error) {
	return s.GitHub.CI(ctx, ghclient.RefOf(key), ignoreChecks)
}
