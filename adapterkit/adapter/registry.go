package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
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
	// Repos are the connection's repos: (GitHub's); empty for an adapter without.
	Repos []string
	// Settings are the connection's settings: as Info.Settings returned them at
	// load, with defaults filled in.
	Settings map[string]any
	// Values are CEL's config on the connection's subjects: config.yaml's
	// settings, without connections and grants, with the connection's repos and
	// settings at the top.
	Values  map[string]any
	Secrets map[string][]byte `json:"-"` // by role, such as write and read
	Grants  map[string]Grant  // by agent
	// Actions and Scopes are the connection's actions: and scopes: as written,
	// each as yamlutil.JSON gives it, which the adapter parses itself; Info.Actions
	// checked them at load.
	Actions map[string]json.RawMessage
	Scopes  map[string]json.RawMessage
	// DataDir is the connection's own directory on the controller's volume, for
	// files it keeps (GitHub's mirrors). Workspace mounts and verify sources are
	// paths under it, and it has the same path wherever the adapter runs.
	DataDir string
	// RunsDir holds each run's directory, RunsDir/<run id>, where a run's pod
	// leaves files for the adapter (GitHub's push bundle); the adapter only reads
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
}

// ScopeSpec is one scope of a connection's vocabulary.
type ScopeSpec struct {
	// Target is what a write under the scope may reach off the subject's
	// connection (TargetRepo); "" for nothing, so such a grant is refused at load.
	Target string `json:"target,omitempty"`
}

// Grant entry targets, as Act.Target and ScopeSpec.Target carry them.
const (
	TargetSubject = "subject" // the default: only the run's subject
	TargetRepo    = "repo"    // the subject's repo, or off its connection the connection's repos
)

// EndAction is an action an agent file's ends: do: may name, carried out by the
// adapter on the run's subject. The grant must list Grant under act:.
type EndAction struct {
	Kind  core.SubjectKind `json:"kind"` // the source kind it applies to
	Grant string           `json:"grant"`
}

// Info describes a compiled-in adapter. Adapters are compiled in, not loaded from
// config, because their code runs next to their connection's secrets.
type Info struct {
	Name         string
	Capabilities []Capability
	// Kinds is what its Source's Kinds returns, available without opening a
	// connection, so agent files type-check at load. Their order is the order
	// queued runs start in, the first kind's ahead of the rest.
	Kinds []KindSchema
	// EndActions are keyed by their full name, <adapter>.<action>.
	EndActions map[string]EndAction
	// Settings checks a connection's settings when config.yaml loads: the
	// connection's settings: block, keyed as there, with its repos: at "repos".
	// It returns them with defaults filled in, as CEL's config and Open see
	// them; an error fails the load. Nil means the adapter takes them as written.
	Settings func(settings map[string]any) (map[string]any, error)
	// Actions, when set, means the adapter's connections have actions (and maybe
	// scopes): it checks a connection's Definitions when config.yaml loads and
	// returns its Vocabulary; an error fails the load. Each error of a joined
	// error is one problem, its message led by its path under the connection
	// (actions.pr.x.rest[0].path: ...). Nil means a connection of the adapter
	// has neither.
	Actions func(d Definitions) (Vocabulary, error)
	// Options, when set, means an agent file's source: on the adapter takes
	// options of its own: its keys other than connection, kind, every,
	// ignore_checks, and closed_within, as plain JSON data (the schedule's
	// schedule, tz, and catch_up). It checks them when the file loads, for a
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
}

var (
	mu       sync.RWMutex
	registry = map[string]*Info{}
)

// Register adds an adapter; it is meant for init functions, and panics on a
// duplicate or malformed Info since that is a build mistake.
func Register(info Info) {
	if !core.ValidOrigin(info.Name) {
		panic(fmt.Sprintf("adapter: bad name %q", info.Name))
	}
	if slices.Contains(info.Capabilities, CapSource) != (len(info.Kinds) > 0) {
		panic(fmt.Sprintf("adapter %s: a source must publish kinds, and only a source", info.Name))
	}
	mu.Lock()
	defer mu.Unlock()
	if registry[info.Name] != nil {
		panic(fmt.Sprintf("adapter %s registered twice", info.Name))
	}
	registry[info.Name] = &info
}

// Builtin reports whether name is a built-in adapter, and so an origin no
// config.yaml connection defines.
func Builtin(name string) bool {
	info, ok := Lookup(name)
	return ok && info.Builtin
}

// Lookup returns the adapter named name.
func Lookup(name string) (*Info, bool) {
	mu.RLock()
	defer mu.RUnlock()
	info, ok := registry[name]
	return info, ok
}

// Names lists the registered adapters, sorted.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	return slices.Sorted(maps.Keys(registry))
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

// ForConnection is the adapter a connection's name implies: a connection is named
// after its adapter, alone or with a -suffix (github, github-jgchn), so agent
// files find a source's adapter without config.yaml. "" when none matches; the
// longest adapter name wins.
func ForConnection(conn string) string {
	best := ""
	for _, name := range Names() {
		if (conn == name || strings.HasPrefix(conn, name+"-")) && len(name) > len(best) {
			best = name
		}
	}
	return best
}
