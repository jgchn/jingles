package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
)

// Capability is one of the four interfaces an adapter may implement, or an
// optional one a handle may have beyond them (as.go).
type Capability string

const (
	CapSource    Capability = "source"
	CapAPI       Capability = "api"
	CapWorkspace Capability = "workspace"
	CapUpkeep    Capability = "upkeep"
)

// Connection is everything one connection of an adapter is opened with: its own
// settings, secrets, definitions, and each agent's grant slice for it, and the
// values CEL's config holds on its subjects, never the global config itself.
// All of it but Secrets and Host is plain data, which a remote adapter is
// opened with (rpc.EncodeConnection); it reads its secrets from its own mounts.
// Values holds CEL's types (durations as time.Duration), which a wire form must
// keep.
type Connection struct {
	Name  string
	Owner string // config.yaml's owner: my login
	// Scope is the connection's scope: what it reaches, as strings its adapter
	// interprets (GitHub's repos); empty for an adapter without.
	Scope []string
	// Settings are the connection's settings: as Info.Settings returned them at
	// load, with defaults filled in.
	Settings map[string]any
	// Values are CEL's config on the connection's subjects: config.yaml's
	// settings, without connections and grants, with the connection's scope (at
	// "scope") and settings at the top.
	Values  map[string]any
	Secrets map[string][]byte `json:"-"` // by role, such as write and read
	Grants  map[string]Grant  // by agent
	// Actions and Scopes are the connection's actions: and scopes: as written,
	// each as yamlutil.JSON gives it, which the adapter parses itself; Info.Actions
	// checked them at load.
	Actions map[string]json.RawMessage
	Scopes  map[string]json.RawMessage
	// DataDir is the connection's own directory on the controller's volume, for
	// files it keeps (a checkout mirror). Workspace mounts and verify sources are
	// paths under it, and it has the same path wherever the adapter runs.
	DataDir string
	// RunsDir holds each run's directory, RunsDir/<run id>, where a run's pod
	// leaves files for the adapter (a tool's RunFiles); the adapter only reads
	// it.
	RunsDir string
	// Host is the controller's services for this connection; nil where the
	// adapter's code still reaches them some other way.
	Host Host `json:"-"`
}

// Definitions are what Info.Actions checks: a connection's actions: and scopes:
// as Connection carries them, and what they may refer to.
type Definitions struct {
	Actions map[string]json.RawMessage
	Scopes  map[string]json.RawMessage
	Secrets []string       // the connection's secret roles
	Values  map[string]any // as Connection.Values
	Images  []string       // the keys of config.yaml's images:
}

// Vocabulary is a connection's actions and scopes as the core checks grants
// against them, as Info.Actions returns it.
type Vocabulary struct {
	Actions map[string]ActionSpec `json:"actions"`
	Scopes  map[string]ScopeSpec  `json:"scopes"`
}

// ActionSpec is one action of a connection's vocabulary.
type ActionSpec struct {
	Read bool `json:"read,omitempty"` // granted under read:; otherwise act:
	// Target, when set, says what the action reaches by its own settings (a
	// Slack post, its webhooks), so a grant off the subject's connection may
	// name it without a scope.
	Target string `json:"target,omitempty"`
	// Reach, when set, is how the run's prompt describes what a read reaches
	// instead of the subject (GitHub's public reads: any public repo outside
	// the watched ones).
	Reach string `json:"reach,omitempty"`
	// Targets are the targets a grant entry of the action may name besides
	// TargetSubject (GitHub's repo), each with how the run's prompt describes
	// what an entry with it reaches; none means only the subject.
	Targets map[string]string `json:"targets,omitempty"`
}

// ScopeSpec is one scope of a connection's vocabulary.
type ScopeSpec struct {
	// Target is what a write under the scope may reach off the subject's
	// connection (GitHub's repo); "" for nothing, so such a grant is refused at
	// load.
	Target string `json:"target,omitempty"`
	// Describe, when set, is how the run's prompt describes what a write under
	// the scope reaches.
	Describe string `json:"describe,omitempty"`
}

// TargetSubject is the default grant entry target, only the run's subject. The
// others are an adapter's own (ActionSpec.Targets).
const TargetSubject = "subject"

// EndAction is an action an agent file's ends: do: may name, carried out by the
// adapter on the run's subject. The grant must list Grant under act:.
type EndAction struct {
	Kind  core.SubjectKind `json:"kind"` // the source kind it applies to
	Grant string           `json:"grant"`
}

// Info describes an adapter: what it serves over the RPC (rpc.InfoOf) and how it
// opens a connection in its own process.
type Info struct {
	Name         string
	Capabilities []Capability
	// Kinds is what its Source's Kinds returns, available without opening a
	// connection, so agent files type-check at load. Their order is the order
	// queued runs start in, the first kind's ahead of the rest.
	Kinds []KindSchema
	// EndActions are keyed by their full name, <adapter>.<action>.
	EndActions map[string]EndAction
	// Settings checks a connection's settings and scope when config.yaml loads:
	// the connection's settings: block, keyed as there, and its scope: list. It
	// returns the settings with defaults filled in, as CEL's config and Open see
	// them (it may add keys of its own, as GitHub's repos from the scope); an
	// error fails the load. Nil means the adapter takes settings as written and
	// no scope.
	Settings func(settings map[string]any, scope []string) (map[string]any, error)
	// Actions, when set, means the adapter's connections have actions (and maybe
	// scopes): it checks a connection's Definitions when config.yaml loads and
	// returns its Vocabulary; an error fails the load. Each error of a joined
	// error is one problem, its message led by its path under the connection
	// (actions.pr.x.rest[0].path: ...). Nil means a connection of the adapter
	// has neither.
	Actions func(d Definitions) (Vocabulary, error)
	// Options, when set, means an agent file's source: on the adapter takes
	// options of its own: its keys other than connection, kind, every, and
	// closed_within, as plain JSON data (the schedule's schedule, tz, and
	// catch_up; GitHub's ignore_checks). It checks them when the file loads, for a
	// source of kind polled every every, and returns them resolved (defaults
	// filled in) as Watch.Options carries them for the agent; they cross the
	// wire, so they are plain JSON data too. An error fails the file, each part
	// of a joined error one problem. Nil means its sources take no options.
	Options func(kind core.SubjectKind, every time.Duration, options map[string]any) (map[string]any, error)
	// Open starts one connection. Its result implements the interface of each
	// capability listed. Nil while the adapter's code still lives elsewhere.
	Open func(ctx context.Context, c Connection) (any, error)
	// Builtin marks an adapter with nothing outside to reach and no secret (the
	// schedule): config.yaml has no connection of it. It is its subjects' origin
	// under its own name, opened once with a Connection of only that name and
	// its Host, and an agent needs no grant entry on it. An agent file's source:
	// names a built-in source by an option of its name (source: { schedule:
	// <cron> }); its subjects are new by nature, so the agent runs once on each
	// one's first sight and takes no triggers or first_sight.
	Builtin bool
	// AlertTo, when set, means the connection can take the engine's alerts: it
	// checks alerts.to, a destination on the connection (a Slack webhook's
	// role, a GitHub issue owner/repo#N), against its Definitions when
	// config.yaml loads. An error fails the load. Nil means it takes none.
	AlertTo func(to string, d Definitions) error
	// Tools are the run-pod commands the adapter ships, built from its source.
	Tools []Tool
	// Reactions are what hold.ack.reaction may name on the adapter's subjects;
	// none means its Acknowledger does not react, or it has none.
	Reactions []string
	// Shorthand, when set, lets an agent file name the adapter's source by one
	// option, source: { <Option>: <value>, ... }, with no connection.
	Shorthand *Shorthand
	// HostReads are the Host reads beyond the connection's own data the
	// adapter's connections are answered on (HostReadStore).
	HostReads []string
	// Pod is what the adapter's pods need; the zero Pod takes the defaults.
	Pod Pod
	// SecretEnv are environment variable names a run pod must not pass to the
	// agent, beyond the ones the engine strips by pattern (*_TOKEN, *_KEY).
	SecretEnv []string
	// ScopeLabel names the connection's scope: in a run's prompt (GitHub's
	// Repos); "" means Scope.
	ScopeLabel string
}

// HostReadStore is the Host's StoreReader: the engine's runs and audit as a
// whole, not only the connection's own.
const HostReadStore = "store"

// Tool is one run-pod command an adapter ships.
type Tool struct {
	// Name is the command on the run pod's PATH, lowercase words joined by -.
	Name string `json:"name"`
	// Package is its main package, relative to the adapter's directory
	// (./cmd/jingles-gh).
	Package string `json:"package"`
	// Allow are the agent's Bash permission rules for it, each Bash(<Name> ...);
	// none means Bash(<Name> *).
	Allow []string `json:"allow,omitempty"`
	// RunFiles are files the tool writes in the run dir (base names), which
	// the agent may not edit.
	RunFiles []string `json:"run_files,omitempty"`
	When     ToolWhen `json:"when,omitzero"`
}

// AllowRules are t's Bash allow rules, Bash(<Name> *) when it lists none.
func (t Tool) AllowRules() []string {
	if len(t.Allow) == 0 {
		return []string{"Bash(" + t.Name + " *)"}
	}
	return t.Allow
}

// Gets reports whether a run with checkout, on a subject of connection
// subject, gets the tool of connection conn.
func (t Tool) Gets(checkout core.Checkout, conn, subject string) bool {
	if t.When.Subject && conn != subject {
		return false
	}
	return len(t.When.Checkout) == 0 || slices.Contains(t.When.Checkout, checkout)
}

// ReservedTools are names no adapter's tool may take: the engine's own run-pod
// commands, and the ones an agent is denied.
var ReservedTools = []string{"sandbox-run", "jingles-save", "gh", "git", "curl", "wget"}

// ToolWhen is which runs get a tool.
type ToolWhen struct {
	// Checkout lists the checkouts the run must have one of; none means any.
	Checkout []core.Checkout `json:"checkout,omitempty"`
	// Subject means only a run whose subject is on the tool's connection.
	Subject bool `json:"subject,omitempty"`
}

// Shorthand is how an agent file names an adapter's source by one option.
type Shorthand struct {
	// Option is the source option whose key names the source (schedule).
	Option string `json:"option"`
	// Kind is the source's kind it means.
	Kind core.SubjectKind `json:"kind"`
	// FirstSight means the agent runs on each subject's first sight (its
	// subjects are new by nature); NoTriggers that it takes no triggers or
	// first_sight of its own.
	FirstSight bool `json:"first_sight,omitempty"`
	NoTriggers bool `json:"no_triggers,omitempty"`
}

// Pod is what an adapter's pods get beyond the runtime's own.
type Pod struct {
	// Memory and CPU are the pod's resources; zero takes the default. Memory's
	// limit covers a cold build of the adapter.
	Memory Resource `json:"memory,omitzero"`
	CPU    Resource `json:"cpu,omitzero"`
	// ReadRuns mounts the runs' dirs read-only (Connection.RunsDir).
	ReadRuns bool `json:"read_runs,omitempty"`
	// Env are environment variables the pod takes from Secrets.
	Env []PodEnv `json:"env,omitempty"`
}

// Resource is one resource's request and limit, in Kubernetes quantities.
type Resource struct {
	Request string `json:"request"`
	Limit   string `json:"limit"`
}

// PodEnv is one environment variable from one key of a Secret.
type PodEnv struct {
	Name     string `json:"name"`
	Secret   string `json:"secret"`
	Key      string `json:"key"`
	Optional bool   `json:"optional,omitempty"`
	// Connection limits it to the connection of this name; "" means every one.
	Connection string `json:"connection,omitempty"`
}

// CheckAlertTo runs AlertTo on to, an error led by alerts.to when the adapter
// takes no alerts or to is not one of its destinations.
func (info *Info) CheckAlertTo(to string, d Definitions) error {
	if info.AlertTo == nil {
		return fmt.Errorf("alerts.to: a %s connection takes no alerts", info.Name)
	}
	if err := info.AlertTo(to, d); err != nil {
		return fmt.Errorf("alerts.to: %w", err)
	}
	return nil
}

// Kind returns the schema of one kind of an adapter's source.
func (info *Info) Kind(kind core.SubjectKind) (KindSchema, bool) {
	for _, k := range info.Kinds {
		if k.Kind == kind {
			return k, true
		}
	}
	return KindSchema{}, false
}
