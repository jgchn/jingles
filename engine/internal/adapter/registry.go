package adapter

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Capability is one of the four interfaces an adapter may implement.
type Capability string

const (
	CapSource    Capability = "source"
	CapAPI       Capability = "api"
	CapWorkspace Capability = "workspace"
	CapUpkeep    Capability = "upkeep"
)

// Connection is everything one connection of an adapter is opened with: its own
// settings, secrets, and each agent's grant slice for it, nothing global.
type Connection struct {
	Name     string
	Settings map[string]any
	Secrets  map[string][]byte // by role, such as write and read
	Grants   map[string]Grant  // by agent
	// Actions are the settings of each action the adapter declares itself
	// (Info.Actions), as it returned them at load; nil for config-defined ones.
	Actions map[string]map[string]any
}

// ActionSpec is an action an adapter declares itself rather than config
// defining it by REST or GraphQL routes, as Info.Actions returns it.
type ActionSpec struct {
	Read bool // granted under read:; otherwise act:
	// Target, when set, says what the action reaches by its own settings (a
	// Slack post, its webhooks), so a grant off the subject's connection may
	// name it without a scope.
	Target string
	// Settings are the action's settings with defaults filled in, as Open sees
	// them in Connection.Actions.
	Settings map[string]any
}

// EndAction is an action an agent file's ends: do: may name, carried out by the
// adapter on the run's subject. The grant must list Grant under act:.
type EndAction struct {
	Kind  core.SubjectKind // the source kind it applies to
	Grant string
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
	// Actions, when set, means the adapter declares its connections' actions
	// itself: it gets each action's settings as written in actions: and the
	// connection's secret roles, and returns every action's spec; an error fails
	// the load. Nil means config's GitHub-shaped routes (rest, graphql, builtin).
	Actions func(actions map[string]map[string]any, secrets []string) (map[string]ActionSpec, error)
	// Open starts one connection. Its result implements the interface of each
	// capability listed. Nil while the adapter's code still lives elsewhere.
	Open func(ctx context.Context, c Connection) (any, error)
	// Builtin marks an adapter with nothing outside to reach and no secret (the
	// schedule): config.yaml has no connection of it. It is its subjects' origin
	// under its own name, opened once with an empty Connection, and an agent
	// needs no grant entry on it.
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
