package config

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
)

// Checker asks connections' adapters about them; *engadapter.Connections is
// one. Its errors wrap engadapter.ErrUnavailable when the adapter could not
// be asked.
type Checker interface {
	// Reported is what connection conn's adapter reported of itself.
	Reported(conn string) (rpc.Info, error)
	// Check runs /v1/check on connection conn's adapter.
	Check(ctx context.Context, conn string, req rpc.CheckRequest) (rpc.CheckResponse, error)
}

// checks is what a config's adapters said of it.
type checks struct {
	off      map[string]error              // connections that may not be used, and why
	dropped  map[string]error              // agents whose grants failed, and why
	builtins map[string]adapter.Vocabulary // the built-ins' vocabularies
	alerts   error                         // alerts: on its connection, as AlertsErr
	// scopeLabels are the connections' adapters' Info.ScopeLabel, by connection.
	scopeLabels map[string]string
}

// errNotChecked is a config no adapter has checked yet.
var errNotChecked = fmt.Errorf("config.yaml's connections are not checked yet: %w", engadapter.ErrUnavailable)

// Checked is c with every connection checked by its adapter, as config.yaml's
// load once did with adapters compiled in: its settings with defaults filled
// in, its actions and scopes as a vocabulary, and the grants on it checked
// against that. A connection that fails its check, or whose adapter cannot be
// asked, is off (Off) until a later Checked passes; an agent with a grant
// that fails is left out of Agents (Dropped). Grants on an off connection stay
// unchecked. c itself is unchanged.
func (c *Config) Checked(ctx context.Context, ch Checker) *Config {
	out := *c
	out.checks = &checks{off: map[string]error{}, dropped: map[string]error{}, builtins: map[string]adapter.Vocabulary{}, scopeLabels: map[string]string{}}
	out.kinds = map[string][]adapter.KindSchema{}
	out.connValues = maps.Clone(c.connValues)
	out.Connections = make(map[string]*Connection, len(c.Connections))
	for _, name := range sortedKeys(c.Connections) {
		cn := *c.Connections[name]
		out.Connections[name] = &cn
		if err := out.checkConnection(ctx, ch, name, &cn); err != nil {
			out.checks.off[name] = err
		}
	}
	for _, name := range engadapter.Builtins {
		if err := out.checkBuiltin(ctx, ch, name); err != nil {
			out.checks.off[name] = err
		}
	}
	out.Agents = map[string]AgentGrants{}
	for _, agent := range sortedKeys(c.Agents) {
		var e errs
		for _, conn := range sortedKeys(c.Agents[agent]) {
			if out.checks.off[conn] == nil {
				out.checkGrant(fmt.Sprintf("agents.%s.%s", agent, conn), conn, c.Agents[agent][conn], &e)
			}
		}
		if len(e) > 0 {
			out.checks.dropped[agent] = errors.Join(e...)
			continue
		}
		out.Agents[agent] = c.Agents[agent]
	}
	return &out
}

func (c *Config) checkConnection(ctx context.Context, ch Checker, name string, cn *Connection) error {
	info, err := ch.Reported(name)
	if err != nil {
		return err
	}
	c.kinds[name] = info.Kinds
	c.checks.scopeLabels[name] = info.ScopeLabel
	path := "connections." + name
	raw := toCEL(reflect.ValueOf(cn.Settings)).(map[string]any)
	// The alerts connection's adapter checks alerts.to with the last check it
	// gets; its problems are the alerts' (Alerts), not the connection's.
	var alertTo string
	if name == c.Alerts.Connection {
		if !info.ChecksAlertTo {
			c.checks.alerts = fmt.Errorf("alerts.connection: a %s connection takes no alerts", cn.Adapter)
		} else {
			alertTo = c.Alerts.To
		}
	}
	if info.ChecksSettings {
		req := rpc.CheckRequest{Settings: raw, Scope: cn.Scope}
		if !info.ChecksActions {
			req.AlertTo, alertTo = alertTo, ""
		}
		resp, err := ch.Check(ctx, name, req)
		if err := c.splitAlerts(err); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		// The adapter may add settings of its own (GitHub's repos), which CEL's
		// config sees in place of an agent setting of the same name.
		for _, k := range sortedKeys(resp.Settings) {
			_, written := cn.Settings[k]
			if _, ok := c.AgentSettings[k]; ok && !written {
				return fmt.Errorf("%s: agent_settings.%s is a setting of the connection's adapter too", path, k)
			}
		}
		cn.Settings = resp.Settings
	}
	c.connValues[name] = c.valuesOn(cn)
	defs := adapter.Definitions{
		Actions: cn.Actions, Scopes: cn.Scopes, Secrets: sortedKeys(cn.Secrets),
		Values: c.connValues[name], Images: sortedKeys(c.Images),
	}
	switch {
	case info.ChecksActions:
		req := rpc.CheckRequestOf(raw, cn.Scope, defs)
		req.AlertTo = alertTo
		resp, err := ch.Check(ctx, name, req)
		if engadapter.Unavailable(err) {
			return err
		}
		// Each problem's message leads with its path under the connection.
		var e []error
		for _, err := range unjoin(c.splitAlerts(err)) {
			e = append(e, fmt.Errorf("%s.%w", path, err))
		}
		if len(e) > 0 {
			return errors.Join(e...)
		}
		if resp.Vocabulary != nil {
			cn.Vocabulary = *resp.Vocabulary
		}
	case len(cn.Actions) > 0 || len(cn.Scopes) > 0:
		return fmt.Errorf("%s: a %s connection has no actions or scopes", path, cn.Adapter)
	case len(cn.Scope) > 0 && !info.ChecksSettings:
		return fmt.Errorf("%s.scope: a %s connection takes none", path, cn.Adapter)
	case alertTo != "":
		req := rpc.CheckRequestOf(nil, nil, defs)
		req.AlertTo = alertTo
		_, err := ch.Check(ctx, name, req)
		if err := c.splitAlerts(err); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

// splitAlerts keeps the problems a check found with alerts.to (led by it) as
// the alerts' and returns the rest.
func (c *Config) splitAlerts(err error) error {
	var rest, alerts []error
	for _, p := range unjoin(err) {
		if strings.HasPrefix(p.Error(), "alerts.to: ") {
			alerts = append(alerts, p)
		} else {
			rest = append(rest, p)
		}
	}
	if len(alerts) > 0 {
		c.checks.alerts = errors.Join(alerts...)
	}
	if len(rest) == 1 {
		return rest[0] // as it came, so Unavailable still finds what it wraps
	}
	return errors.Join(rest...)
}

// AlertsErr is why alerts: does not check out on its connection's adapter (the
// adapter takes no alerts, or refuses alerts.to); nil when it does, or before
// the config is checked.
func (c *Config) AlertsErr() error {
	if c.checks == nil {
		return nil
	}
	return c.checks.alerts
}

// checkBuiltin checks a built-in, which has no settings and no definitions:
// an API among them has a vocabulary all the same (the jingles API).
func (c *Config) checkBuiltin(ctx context.Context, ch Checker, name string) error {
	info, err := ch.Reported(name)
	if err != nil {
		return err
	}
	c.kinds[name] = info.Kinds
	if !info.ChecksActions {
		return nil
	}
	resp, err := ch.Check(ctx, name, rpc.CheckRequest{})
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if resp.Vocabulary != nil {
		c.checks.builtins[name] = *resp.Vocabulary
	}
	return nil
}

// Off is why connection conn (or a built-in) may not be used now: it failed
// its check, or its adapter could not be asked (wrapping
// engadapter.ErrUnavailable); nil when it passed.
func (c *Config) Off(conn string) error {
	if c.checks == nil {
		return errNotChecked
	}
	if err := c.checks.off[conn]; err != nil {
		if engadapter.Unavailable(err) {
			return fmt.Errorf("connection %s is off: %w", conn, err)
		}
		return fmt.Errorf("connection %s is off (%w): %w", conn, engadapter.ErrUnavailable, err)
	}
	return nil
}

// Dropped is why agent's grants are left out of Agents: one failed its check.
func (c *Config) Dropped(agent string) error {
	if c.checks == nil {
		return nil
	}
	return c.checks.dropped[agent]
}

// schema is the schema of kind on connection conn, as its adapter reported it.
func (c *Config) schema(conn string, kind core.SubjectKind) (adapter.KindSchema, bool) {
	for _, k := range c.kinds[conn] {
		if k.Kind == kind {
			return k, true
		}
	}
	return adapter.KindSchema{}, false
}

// Live is the config the controller runs on: the newest config.yaml that
// loaded, checked by its adapters (Checked) whenever it reloads or they report
// something new (Refresh). A connection that turns off, or an agent whose
// grant fails, is alerted once per problem. It is safe for concurrent use.
type Live struct {
	Checker Checker
	Alert   func(kind, text string) // nil only logs nothing

	mu       sync.Mutex
	raw      *Config
	cur      atomic.Pointer[Config]
	reported map[string]string // problems alerted, by connection or agent
}

// NewLive is the live config of raw, checked.
func NewLive(ctx context.Context, raw *Config, ch Checker, alert func(kind, text string)) *Live {
	l := &Live{Checker: ch, Alert: alert, reported: map[string]string{}}
	l.Set(ctx, raw)
	return l
}

// Get is the current checked config.
func (l *Live) Get() *Config { return l.cur.Load() }

// Set makes raw, a config.yaml that loaded, current, checked.
func (l *Live) Set(ctx context.Context, raw *Config) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.raw = raw
	l.check(ctx)
}

// Refresh checks the current config.yaml again, after its adapters reported.
func (l *Live) Refresh(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.check(ctx)
}

func (l *Live) check(ctx context.Context) {
	c := l.raw.Checked(ctx, l.Checker)
	l.cur.Store(c)
	problems := map[string]string{}
	for conn, err := range c.checks.off {
		// An adapter that cannot be asked is alerted where it is found.
		if !engadapter.Unavailable(err) {
			problems["connection "+conn] = c.Off(conn).Error()
		}
	}
	for agent, err := range c.checks.dropped {
		problems["agent "+agent] = fmt.Sprintf("agent %s is off: %v", agent, err)
	}
	if err := c.AlertsErr(); err != nil {
		problems["alerts"] = err.Error()
	}
	for _, k := range slices.Sorted(maps.Keys(problems)) {
		if l.reported[k] != problems[k] && l.Alert != nil {
			l.Alert("config", problems[k])
		}
	}
	l.reported = problems
}
