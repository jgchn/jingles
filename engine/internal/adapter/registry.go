package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// Builtins are the built-in adapters' connections, each named after its
// adapter: config.yaml has no connection of them, and they always run.
var Builtins = []string{"jingles", "schedule"}

// Builtin reports whether name is a built-in adapter's connection.
func Builtin(name string) bool { return slices.Contains(Builtins, name) }

// ErrNotReported is an adapter no connection of which has reported itself yet.
var ErrNotReported = errors.New("has not reported itself yet")

// Registry is what each adapter reported of itself (/v1/info), by adapter
// name, as Connections.Discover fills it: what agent files are checked
// against, and the schemas stored snapshots are read with. An adapter keeps
// what it last reported while it is down, so its agents stay checked. It is
// safe for concurrent use; the zero value is empty.
type Registry struct {
	mu       sync.Mutex
	adapters map[string]*reported
	gen      uint64
}

type reported struct {
	info   rpc.Info
	client *remote.Client // a connection's, which answers /v1/options
	// options are Info.Options' answers by request, which hold while info does.
	options map[string]optionsAnswer
	// retry says an Options call found the adapter unavailable, so what was
	// checked is checked again once it reports.
	retry bool
}

type optionsAnswer struct {
	options map[string]any
	err     error
}

// optionsTimeout bounds an agent file's /v1/options call.
const optionsTimeout = 30 * time.Second

// NewRegistry is a registry of infos, which a client answers nothing for:
// for tests that check against schemas alone.
func NewRegistry(infos ...rpc.Info) *Registry {
	r := &Registry{}
	for _, info := range infos {
		r.set(info, nil)
	}
	return r
}

// Generation changes whenever an adapter reports something new, so what was
// checked against the registry is checked again.
func (r *Registry) Generation() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gen
}

// set records what adapter info.Name reported through client, and reports
// whether it changed.
func (r *Registry) set(info rpc.Info, client *remote.Client) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adapters == nil {
		r.adapters = map[string]*reported{}
	}
	old := r.adapters[info.Name]
	if old != nil && reflect.DeepEqual(old.info, info) {
		old.client = client
		if !old.retry {
			return false
		}
		old.retry = false
		r.gen++
		return true
	}
	r.adapters[info.Name] = &reported{info: info, client: client, options: map[string]optionsAnswer{}}
	r.gen++
	return true
}

// Info is what adapter name reported.
func (r *Registry) Info(name string) (rpc.Info, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a := r.adapters[name]; a != nil {
		return a.info, true
	}
	return rpc.Info{}, false
}

// Adapter is adapter name as agent files see it: its reported Info, whose
// Options asks the adapter (each answer kept while the Info holds).
func (r *Registry) Adapter(name string) (*adapter.Info, error) {
	info, ok := r.Info(name)
	if !ok {
		return nil, fmt.Errorf("adapter %s %w", name, ErrNotReported)
	}
	out := info.Adapter()
	if info.ChecksOptions {
		out.Options = func(kind core.SubjectKind, every time.Duration, options map[string]any) (map[string]any, error) {
			return r.options(name, rpc.OptionsRequest{Kind: kind, Every: every, Options: options})
		}
	}
	return &out, nil
}

func (r *Registry) options(name string, req rpc.OptionsRequest) (map[string]any, error) {
	key, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	a := r.adapters[name]
	var ans optionsAnswer
	ok := a != nil
	if ok {
		ans, ok = a.options[string(key)]
	}
	r.mu.Unlock()
	switch {
	case a == nil:
		return nil, fmt.Errorf("adapter %s %w", name, ErrNotReported)
	case ok:
		return ans.options, ans.err
	}
	if a.client == nil {
		return nil, fmt.Errorf("adapter %s: no connection to ask", name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), optionsTimeout)
	defer cancel()
	opts, err := a.client.Options(ctx, req)
	r.mu.Lock()
	defer r.mu.Unlock()
	if Unavailable(err) || ctx.Err() != nil {
		a.retry = true
		return nil, fmt.Errorf("adapter %s: %w", name, err)
	}
	a.options[string(key)] = optionsAnswer{opts, err}
	return opts, err
}

// Names are the adapters that reported, sorted.
func (r *Registry) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.adapters))
}

// ForConnection is the adapter a connection's name implies: a connection is
// named after its adapter, alone or with a -suffix (github, github-jgchn), so
// agent files and stored snapshots find a connection's adapter without
// config.yaml. "" when no adapter that reported matches; the longest name wins.
func (r *Registry) ForConnection(conn string) string {
	best := ""
	for _, name := range r.Names() {
		if (conn == name || strings.HasPrefix(conn, name+"-")) && len(name) > len(best) {
			best = name
		}
	}
	return best
}

// Kinds are the kinds of the adapter of connection conn, in the order it
// lists them; nil before it reported.
func (r *Registry) Kinds(conn string) []adapter.KindSchema {
	info, _ := r.Info(r.ForConnection(conn))
	return info.Kinds
}

// Schema is the schema of key's kind, from its origin's adapter.
func (r *Registry) Schema(key core.SubjectKey) (adapter.KindSchema, error) {
	name := r.ForConnection(key.Origin)
	info, ok := r.Info(name)
	if !ok {
		return adapter.KindSchema{}, fmt.Errorf("subject %s: no adapter of origin %s %w", key, key.Origin, ErrNotReported)
	}
	schema, ok := info.Kind(key.Kind)
	if !ok {
		return adapter.KindSchema{}, fmt.Errorf("subject %s: adapter %s has no kind %s", key, name, key.Kind)
	}
	return schema, nil
}
