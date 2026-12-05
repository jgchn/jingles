// Package wire registers the GitHub adapter and opens a connection with all of
// its parts: the connection's Source, Workspace, Upkeep, and end actions
// (package github), its API (ghapi), review delivery behind both (review), and
// the push built-in (push), over one client. Everything comes from the
// Connection: its settings and secrets, its Host for the controller's services,
// its DataDir for the mirrors, and its RunsDir for the bundles runs leave.
package wire

import (
	"context"
	"maps"
	"os"
	"regexp"
	"strconv"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	ghadapter "github.com/jgchn/jingles/engine/internal/adapter/github"
	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/adapter/github/ghapi"
	"github.com/jgchn/jingles/engine/internal/adapter/github/mirror"
	"github.com/jgchn/jingles/engine/internal/adapter/github/push"
	"github.com/jgchn/jingles/engine/internal/adapter/github/review"
)

// Info is the GitHub adapter.
var Info = ghadapter.Info(func(ctx context.Context, c adapter.Connection) (any, error) { return Open(ctx, c) })

func init() { adapter.Register(Info) }

// Open opens connection c: a *ghapi.Conn, which is every capability the
// adapter has.
func Open(ctx context.Context, c adapter.Connection) (*ghapi.Conn, error) {
	c = withEnvSecrets(c)
	mirrors := &mirror.Mirrors{DataDir: c.DataDir}
	deps := ghadapter.Deps{
		Mirrors: mirrors,
		Reviews: func(api ghadapter.API) adapter.Upkeep {
			client, _ := api.(*ghclient.Client)
			return &review.Delivery{Host: c.Host, GitHub: client}
		},
	}
	pusher := func(client *ghclient.Client, token string) ghapi.Pusher {
		return &push.Pusher{Host: c.Host, GitHub: client, Mirrors: mirrors, RunsDir: c.RunsDir, Token: token, BranchPattern: IssueBranch}
	}
	return ghapi.Open(ctx, c, deps, ghapi.Deps{}, pusher)
}

// envSecrets are where deploys from before connections gave the github
// connection its tokens: the environment, which is still the only place the
// optional public token comes from. A role its Secrets do not mount is taken
// from there.
var envSecrets = map[string]string{"write": "GITHUB_TOKEN", "read": "GITHUB_READ_TOKEN", "public": "GITHUB_PUBLIC_TOKEN"}

// withEnvSecrets is c with envSecrets filled in, for the connection named
// github alone.
func withEnvSecrets(c adapter.Connection) adapter.Connection {
	if c.Name != ghadapter.Name {
		return c
	}
	secrets := maps.Clone(c.Secrets)
	if secrets == nil {
		secrets = map[string][]byte{}
	}
	for role, env := range envSecrets {
		if v := os.Getenv(env); secrets[role] == nil && v != "" {
			secrets[role] = []byte(v)
		}
	}
	c.Secrets = secrets
	return c
}

// IssueBranch is the branch a create-ref push may make: jingles/issue-<n> for an
// issue, as today's issue implementer; none for anything else.
func IssueBranch(run *core.Run) *regexp.Regexp {
	if run.Subject.Kind != core.KindIssue {
		return nil
	}
	return regexp.MustCompile(`^jingles/issue-` + strconv.Itoa(ghclient.RefOf(run.Subject).Number) + `$`)
}
