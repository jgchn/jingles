// Package github is the GitHub adapter's connection. Its Source lists and
// snapshots PRs and issues, its Workspace mounts a repo's mirror for a
// checkout, its Upkeep runs review delivery, and it carries out its end
// actions, all through ghclient, which it wraps for now. Its API, the GitHub
// half of api-proxy, is in ghapi, whose Open opens a connection with it; ghconf
// parses and checks its connections' actions and scopes; wire is the adapter's
// Info, which opens a connection with all of them.
package github

import (
	"context"
	"fmt"
	"regexp"
	"slices"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	ghclient "github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghconf"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// Name is the adapter's name.
const Name = "github"

// Info is the adapter's Info with open as its Open. wire's has the Open that
// makes every part; ghapi's tests use it without one.
func Info(open func(context.Context, adapter.Connection) (any, error)) adapter.Info {
	return adapter.Info{
		Name:         Name,
		Capabilities: []adapter.Capability{adapter.CapSource, adapter.CapWorkspace, adapter.CapUpkeep, adapter.CapAPI},
		Kinds:        []adapter.KindSchema{PR, Issue},
		Open:         open,
		EndActions:   EndActions,
		Settings:     CheckSettings,
		Options:      Options,
		Actions:      ghconf.Check,
		AlertTo:      CheckAlertTo,
		Reactions:    slices.Clone(ghclient.ReactionContents),
		Pod:          Pod,
		ScopeLabel:   "Repos",
		Tools:        Tools,
	}
}

// Tools are the run-pod tools (package runpod), each allowed with any
// arguments: the API ones on every run with a grant on the connection, and the
// git ones only where the connection holds the run's checkout.
var Tools = []adapter.Tool{
	{Name: "jingles-gh-get", Package: "./cmd/jingles-gh-get"},
	{Name: "jingles-gh", Package: "./cmd/jingles-gh"},
	{Name: "jingles-git", Package: "./cmd/jingles-git",
		When: adapter.ToolWhen{Checkout: []core.Checkout{core.CheckoutRead, core.CheckoutWrite}, Subject: true}},
	{Name: "jingles-push", Package: "./cmd/jingles-push", RunFiles: []string{ghcore.BundleFile},
		When: adapter.ToolWhen{Checkout: []core.Checkout{core.CheckoutWrite}, Subject: true}},
}

// Pod is what the adapter's pods get: room for a cold build of the adapter,
// and the runs' dirs, where push reads the bundle a run leaves. The connection
// named github takes the optional public token from the environment (wire).
var Pod = adapter.Pod{
	Memory:   adapter.Resource{Request: "512Mi", Limit: "1Gi"},
	CPU:      adapter.Resource{Request: "500m", Limit: "2"},
	ReadRuns: true,
	Env: []adapter.PodEnv{{Name: "GITHUB_PUBLIC_TOKEN", Secret: "jingles-github-public", Key: "GITHUB_PUBLIC_TOKEN",
		Optional: true, Connection: Name}},
}

var issueRefRE = regexp.MustCompile(`^[\w.-]+/[\w.-]+#[1-9]\d*$`)

// CheckAlertTo is Info.AlertTo: alerts go to an issue, owner/repo#number, as
// a comment (Notify).
func CheckAlertTo(to string, _ adapter.Definitions) error {
	if !issueRefRE.MatchString(to) {
		return fmt.Errorf("want an issue, owner/repo#number, got %q", to)
	}
	return nil
}

// EndActions are the adapter's end actions.
var EndActions = map[string]adapter.EndAction{
	// Jingles' own approvals of older heads still count toward branch
	// protection, so an end that does not find the PR ready takes them back.
	"github.dismiss_stale_approvals": {Kind: ghcore.KindPR, Grant: "pr.review.dismiss"},
}

// ci is the CI state of a PR's head.
var ci = adapter.Object(map[string]adapter.Type{
	"state": adapter.String,
	"checks": adapter.ListOf(adapter.Object(map[string]adapter.Type{
		"name": adapter.String, "status": adapter.String, "conclusion": adapter.String,
	})),
	"held_runs": adapter.ListOf(adapter.Object(map[string]adapter.Type{
		"id": adapter.Int, "name": adapter.String, "path": adapter.String,
	})),
})

// ask is an agent's newest comment that mentions someone. reactions has every
// GitHub reaction content as a key, so it is a map rather than an object.
var ask = adapter.Object(map[string]adapter.Type{
	"comment_id": adapter.Int,
	"mentions":   adapter.ListOf(adapter.String),
	"created_at": adapter.Timestamp,
	"reactions":  adapter.MapOf(adapter.Int),
})

// PR is what ghclient.PR.CEL emits.
var PR = adapter.KindSchema{Kind: ghcore.KindPR, Fields: map[string]adapter.Type{
	"kind":              adapter.String,
	"repo":              adapter.String,
	"number":            adapter.Int,
	"node_id":           adapter.String,
	"title":             adapter.String,
	"author":            adapter.String,
	"version":           adapter.String,
	"head_ref":          adapter.String,
	"head_repo":         adapter.String,
	"base":              adapter.String,
	"state":             adapter.String,
	"draft":             adapter.Bool,
	"mergeable":         adapter.String,
	"additions":         adapter.Int,
	"deletions":         adapter.Int,
	"changed_files":     adapter.Int,
	"ci":                ci,
	"labels":            adapter.ListOf(adapter.String),
	"requested_now":     adapter.Bool,
	"requested_ever":    adapter.Bool,
	"last_requested_at": adapter.Timestamp,
	"activity_at":       adapter.Timestamp,
	"mentioned_at":      adapter.Timestamp,
	"updated_at":        adapter.Timestamp,
	"closed_at":         adapter.Timestamp,
}}

// Issue is what ghclient.Issue.CEL emits.
var Issue = adapter.KindSchema{Kind: ghcore.KindIssue, Fields: map[string]adapter.Type{
	"kind":         adapter.String,
	"repo":         adapter.String,
	"number":       adapter.Int,
	"node_id":      adapter.String,
	"title":        adapter.String,
	"author":       adapter.String,
	"state":        adapter.String,
	"state_reason": adapter.String,
	"labels":       adapter.ListOf(adapter.String),
	"assignees":    adapter.ListOf(adapter.String),
	"body_hash":    adapter.String,
	"asks":         adapter.MapOf(ask), // by agent name
	"activity_at":  adapter.Timestamp,
	"created_at":   adapter.Timestamp,
	"updated_at":   adapter.Timestamp,
	"closed_at":    adapter.Timestamp,
	"closed_by":    adapter.String,
	"recheck_slot": adapter.Int,
}}
