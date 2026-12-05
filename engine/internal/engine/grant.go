package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
	"github.com/jgchn/jingles/engine/internal/proxy"
	"github.com/jgchn/jingles/engine/internal/store"
)

// RenderGrant is the agent's grant as its prompt sees it (cluster-prompt.md's
// $JINGLES_GRANT), so the agent knows what it may do without the agent file
// repeating the grant. It is the grant on conn, the subject's connection.
func RenderGrant(cfg *config.Config, agent, conn string) string {
	g := cfg.Grant(agent, conn)
	if g == nil {
		return "No grant: every call through api-proxy is refused."
	}
	var b strings.Builder
	b.WriteString("What api-proxy lets this run do on GitHub, all on this run's subject unless an action says otherwise:\n")
	if !g.Subjects.IsZero() {
		fmt.Fprintf(&b, "- Subjects: %s\n", strings.TrimSpace(g.Subjects.Source))
	}
	repos := cfg.GrantRepos(agent, conn)
	fmt.Fprintf(&b, "- Repos: %s\n", strings.Join(repos, ", "))
	if len(g.Read) > 0 {
		var reads []string
		for _, en := range g.Read {
			var notes []string
			if a := cfg.Actions(conn)[en.Action]; a != nil && a.Token == config.TokenPublic {
				notes = append(notes, "public repos outside the watched ones, any number")
			} else if en.Target == config.TargetRepo {
				notes = append(notes, "any number in the subject's repo")
			}
			if en.Max > 0 {
				notes = append(notes, fmt.Sprintf("at most %d per run", en.Max))
			}
			if len(notes) > 0 {
				reads = append(reads, fmt.Sprintf("%s (%s)", en.Action, strings.Join(notes, ", ")))
			} else {
				reads = append(reads, en.Action)
			}
		}
		fmt.Fprintf(&b, "- Read: %s\n", strings.Join(reads, ", "))
	}
	if len(g.Act) == 0 {
		b.WriteString("- Act: nothing; every write is refused.\n")
	} else {
		b.WriteString("- Act:\n")
	}
	for _, en := range g.Act {
		var notes []string
		if en.Scope != "" {
			notes = append(notes, "scope "+en.Scope)
		}
		notes = append(notes, fmt.Sprintf("at most %d per run", cfg.CallLimit(en)))
		if en.Target == config.TargetRepo {
			notes = append(notes, "anywhere in the subject's repo")
		}
		fmt.Fprintf(&b, "  - %s (%s)\n", en.Action, strings.Join(notes, ", "))
	}
	b.WriteString("Anything else is refused with a reason; a refusal is an answer, not an error to retry.")
	return b.String()
}

// SnapshotSource is the live snapshot reads api-proxy falls back to;
// *github.Client is one.
type SnapshotSource interface {
	Snapshot(ctx context.Context, kind core.SubjectKind, ref github.Ref, opts github.SnapshotOptions) (core.Snapshot, error)
	CI(ctx context.Context, ref github.Ref, ignoreChecks []string) (github.CI, error)
}

// Snapshots implements proxy.Snapshots: the subject as the watch last stored it,
// or a live read when the watch has not seen it, and CI read live, since scopes
// such as when-green must see the head as it is now.
type Snapshots struct {
	Store  *store.Store
	GitHub SnapshotSource
	Config func() *config.Config
}

var _ proxy.Snapshots = (*Snapshots)(nil)

func (s *Snapshots) Subject(ctx context.Context, kind core.SubjectKind, key core.SubjectKey) (core.Snapshot, error) {
	snap, err := s.Store.GetSubject(ctx, key)
	if err == nil && snap.Key().Kind == kind {
		return snap, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return s.GitHub.Snapshot(ctx, kind, github.RefOf(key), github.SnapshotOptions{IncludeTeams: s.Config().Settings(key.Origin).Review.IncludeTeamRequests})
}

func (s *Snapshots) CI(ctx context.Context, key core.SubjectKey, ignoreChecks []string) (github.CI, error) {
	return s.GitHub.CI(ctx, github.RefOf(key), ignoreChecks)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
