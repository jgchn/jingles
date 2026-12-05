package proxy

import (
	"context"
	"errors"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
	"github.com/jgchn/jingles/engine/internal/store"
)

// SnapshotSource is the live snapshot reads api-proxy falls back to;
// *github.Client is one.
type SnapshotSource interface {
	Snapshot(ctx context.Context, kind core.SubjectKind, ref github.Ref, opts github.SnapshotOptions) (core.Snapshot, error)
	CI(ctx context.Context, ref github.Ref, ignoreChecks []string) (github.CI, error)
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
	return s.GitHub.Snapshot(ctx, kind, github.RefOf(key), github.SnapshotOptions{IncludeTeams: s.Config().Settings(key.Origin).Review.IncludeTeamRequests})
}

func (s *StoredSnapshots) CI(ctx context.Context, key core.SubjectKey, ignoreChecks []string) (github.CI, error) {
	return s.GitHub.CI(ctx, github.RefOf(key), ignoreChecks)
}
