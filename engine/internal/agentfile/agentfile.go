// Package agentfile parses and validates agent files: Markdown with YAML
// frontmatter, where kind: agent marks an agent and the engine keys say when it
// runs and how it ends. Files without frontmatter are criteria (gate and judge
// criteria, shared prompt parts). An agent set is every file of one agents
// ConfigMap.
package agentfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/policy"
	"github.com/jgchn/jingles/adapterkit/yamlutil"
)

// Agent is one validated agent file.
type Agent struct {
	File        string // its name in the set, e.g. pr-reviewer.md
	Name        string
	Description string
	Model       string
	Tools       []string
	Runtime     core.Runtime
	Run         string // runtime script: the code file
	Checkout    core.Checkout
	Image       string // a key of config images:; "" for the runtime's default
	Source      *Source
	Triggers    yamlutil.Named[policy.Expr]
	FirstSight  policy.Expr
	Hold        *Hold
	ResultLine  string // VERDICT, STATUS, ...
	Ends        map[string]*End
	Rounds      int    // runs per subject until a person wakes it; 0 means no cap
	Stuck       string // the end state for a subject that hit Rounds or a no-op handoff
	Gate        string // a criteria file
	Body        string // the prompt after the frontmatter
}

// MaxClosedWithin bounds source.closed_within, so the closed listing stays short.
const MaxClosedWithin = 90 * 24 * time.Hour

// Source says where the agent's subjects come from, which kind, and how often
// its triggers look at them.
type Source struct {
	Connection string // a connection of config.yaml, and its subjects' origin
	// Adapter is the connection's adapter, implied by its name (forge-team is a
	// forge connection), so a file loads without config.yaml; config.CheckAgent
	// confirms it against connections:. "" when the file loaded without adapters.
	Adapter string
	Kind    core.SubjectKind
	Every   time.Duration
	// ClosedWithin also watches subjects closed this recently: their triggers run
	// on them (a reopen request, say). Zero means open subjects only.
	ClosedWithin time.Duration
	// Options are the source's options as its adapter resolved them
	// (Info.Options), which Watch.Options carries; nil for none. Loaded without
	// adapters, they are as written.
	Options map[string]any
	// Builtin says the source's adapter is built in (Info.Builtin): an agent
	// needs no grant entry on it.
	Builtin bool
}

// Conn is the config.yaml connection whose grant entry the source needs: ""
// for a built-in adapter's source, which needs none.
func (s *Source) Conn() string {
	if s == nil || s.Builtin {
		return ""
	}
	return s.Connection
}

// Hold delays runs that some triggers start until Until holds.
type Hold struct {
	For   []string // trigger names, or first_sight
	Until policy.Expr
	Ack   *Ack
}

// Ack reacts once to a comment matching Match while a run is held.
type Ack struct {
	Match    *regexp.Regexp
	Reaction string
}

// End is what follows one end state.
type End struct {
	Next string // hand the subject to this agent
	Ping string // send one alert of this kind per version
	// Text is the ping's message, with PingPlaceholders filled in; without it the
	// engine builds one from the kind.
	Text string
	// If gates next: and ping:, when the run ends.
	If policy.Expr
	// Until holds the ping back until it is true on the version the run ended on
	// (green CI, say); a newer version or a close drops it.
	Until policy.Expr
	// AfterClose sends the ping even once the subject closed, for an end whose run
	// closed it; a ping is otherwise about an open subject.
	AfterClose bool
	// Do is an end action (one of EndActions), carried out whenever a run ends
	// in this state, whatever if: says: what it undoes is not only the owner's.
	Do string
	// Action is what Do names, as its adapter declares it; zero when the file
	// loaded without adapters.
	Action EndAction
}

// EndAction is an action an end's do: names. The grant must list Grant under
// act:, so an agent file cannot do more than its grant allows.
type EndAction struct {
	Adapter string
	Kind    core.SubjectKind
	Grant   string // granted on the source's connection
}

// Adapters are what agent files are checked against: the adapters as they
// reported themselves. *engadapter.Registry is one.
type Adapters interface {
	// Adapter is adapter name's Info; an error says why there is none (it has
	// not reported).
	Adapter(name string) (*adapter.Info, error)
	// ForConnection is the adapter a connection's name implies; "" for none.
	ForConnection(conn string) string
	Names() []string
}

// EndActions are the actions do: may name: those every adapter declares, for
// a source on any connection of that adapter.
func EndActions(adapters Adapters) map[string]EndAction {
	out := map[string]EndAction{}
	for _, name := range adapters.Names() {
		info, err := adapters.Adapter(name)
		if err != nil {
			continue
		}
		for act, ea := range info.EndActions {
			out[act] = EndAction{Adapter: name, Kind: ea.Kind, Grant: ea.Grant}
		}
	}
	return out
}

// FirstSight is the name hold.for uses for the first_sight expression.
const FirstSight = "first_sight"

// DefaultEvery is a source's poll interval when it names none.
const DefaultEvery = time.Minute

// frontmatter is the YAML as written; Agent is what it means.
type frontmatter struct {
	Kind        string                      `yaml:"kind"`
	Name        string                      `yaml:"name"`
	Description string                      `yaml:"description"`
	Model       string                      `yaml:"model"`
	Tools       toolList                    `yaml:"tools"`
	Runtime     string                      `yaml:"runtime"`
	Run         string                      `yaml:"run"`
	Checkout    string                      `yaml:"checkout"`
	Image       string                      `yaml:"image"`
	Source      *sourceYAML                 `yaml:"source"`
	Triggers    yamlutil.Named[policy.Expr] `yaml:"triggers"`
	FirstSight  policy.Expr                 `yaml:"first_sight"`
	Hold        *holdYAML                   `yaml:"hold"`
	ResultLine  string                      `yaml:"result_line"`
	Ends        yamlutil.Named[endYAML]     `yaml:"ends"`
	Rounds      int                         `yaml:"rounds"`
	Stuck       string                      `yaml:"stuck"`
	Gate        string                      `yaml:"gate"`
}

type sourceYAML struct {
	Connection   string             `yaml:"connection"`
	Kind         string             `yaml:"kind"`
	Every        *yamlutil.Duration `yaml:"every"`
	ClosedWithin yamlutil.Duration  `yaml:"closed_within"`
	// Options are its other keys, which its adapter checks (Info.Options).
	Options map[string]any `yaml:",inline"`
}

type holdYAML struct {
	For   []string    `yaml:"for"`
	Until policy.Expr `yaml:"until"`
	Ack   *struct {
		Match    string `yaml:"match"`
		Reaction string `yaml:"reaction"`
	} `yaml:"ack"`
}

type endYAML struct {
	Next       string      `yaml:"next"`
	Ping       string      `yaml:"ping"`
	Text       string      `yaml:"text"`
	If         policy.Expr `yaml:"if"`
	Until      policy.Expr `yaml:"until"`
	AfterClose bool        `yaml:"after_close"`
	Do         string      `yaml:"do"`
}

// toolList is "Bash, Read" or a YAML list.
type toolList []string

func (t *toolList) UnmarshalYAML(n *yaml.Node) error {
	var raw []string
	switch n.Kind {
	case yaml.ScalarNode:
		raw = strings.Split(n.Value, ",")
	case yaml.SequenceNode:
		if err := n.Decode(&raw); err != nil {
			return err
		}
	default:
		return fmt.Errorf("line %d: tools is a comma-separated string or a list", n.Line)
	}
	*t = nil
	for _, s := range raw {
		if s = strings.TrimSpace(s); s != "" {
			*t = append(*t, s)
		}
	}
	return nil
}

// Tool rules: the engine renders settings.json allow rules from this table, so a
// tool not in it can never be granted by an agent file.
//   - Bash: only the run-pod tools: the ones the agent's adapters ship, plus
//     sandbox-run and jingles-save; never raw gh, git, or curl.
//   - Read, Grep, Glob: the checkout and the run dir.
//   - Write: only the run dir.
//   - Edit: the checkout, never .git; only with checkout: write.
var tools = map[string]struct{ needsWriteCheckout bool }{
	"Bash":  {},
	"Read":  {},
	"Grep":  {},
	"Glob":  {},
	"Write": {},
	"Edit":  {needsWriteCheckout: true},
}

// grantKeys may never appear in an agent file: a prompt change must not be able
// to widen what an agent may do.
var grantKeys = []string{"subjects", "scope", "repos", "read", "act", "grant", "grants", "scopes", "actions", "images"}

// installKeys are the only frontmatter keys claude --agent sees, as today.
var installKeys = []string{"name", "description", "tools", "model"}

// PingPlaceholders are what an end's text: may name: the agent, the subject's
// label, and the run's detail as ": <detail>" ("" when it gave none).
var PingPlaceholders = []string{"{agent}", "{subject}", "{detail}"}

var (
	nameRE           = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	triggerRE        = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	stateRE          = regexp.MustCompile(`^[A-Z][A-Z_]*$`)
	pingRE           = regexp.MustCompile(`^[a-z][a-z_]*$`)
	placeholderRE    = regexp.MustCompile(`\{[a-z_]*\}`)
	imageKeyRE       = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	importRE         = regexp.MustCompile(`(?m)^[ \t]*@\S`) // Claude Code's import syntax
	ErrNoFrontmatter = errors.New("no frontmatter")
	frontPrefix      = "---\n"
	frontEnd         = "\n---\n"
)

// splitFrontmatter returns the frontmatter YAML and the body, or ErrNoFrontmatter.
func splitFrontmatter(text string) (string, string, error) {
	if !strings.HasPrefix(text, frontPrefix) {
		return "", "", ErrNoFrontmatter
	}
	head, body, ok := strings.Cut(text[len(frontPrefix):], frontEnd)
	if !ok {
		return "", "", errors.New("frontmatter has no closing ---")
	}
	return head, body, nil
}

// checkImports rejects `@path` lines, which would pull files from outside the
// set into the prompt.
func checkImports(text string) error {
	if loc := importRE.FindStringIndex(text); loc != nil {
		line := strings.Count(text[:loc[0]], "\n") + 1
		return fmt.Errorf("line %d: @ imports are not allowed", line)
	}
	return nil
}

// Parse parses and validates one agent file on its own; Load checks what spans
// files (duplicate names, next:, run:, gate:). A file without frontmatter gives
// ErrNoFrontmatter: it is criteria, not an agent. With validation errors it still
// returns the agent as far as it parsed, so Load can tell which name it claims.
// Its source, CEL, and end actions are checked against adapters, the source's
// adapter's schema and options; with nil adapters (a run pod, which has none)
// only as far as they go without them.
func Parse(file, text string, adapters Adapters) (*Agent, error) {
	head, body, err := splitFrontmatter(text)
	if err != nil {
		return nil, err
	}
	if err := checkImports(text); err != nil {
		return nil, err
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(head), &root); err != nil {
		return nil, fmt.Errorf("frontmatter: %w", err)
	}
	if len(root.Content) != 1 || root.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("frontmatter is not a mapping")
	}
	m := root.Content[0]
	for i := 0; i < len(m.Content); i += 2 {
		if k := m.Content[i].Value; slices.Contains(grantKeys, k) {
			return nil, fmt.Errorf("%s: grants live in config.yaml, not in an agent file", k)
		} else if k == "watch" {
			return nil, fmt.Errorf("watch: is now source: { connection: <connection>, kind: %s, every: ... }", allKinds(adapters))
		}
	}
	var fm frontmatter
	dec := yaml.NewDecoder(bytes.NewReader([]byte(head)))
	dec.KnownFields(true)
	if err := dec.Decode(&fm); err != nil {
		return nil, fmt.Errorf("frontmatter: %w", err)
	}
	if fm.Kind != "agent" {
		return nil, fmt.Errorf("kind is %q; agent files have kind: agent, criteria have no frontmatter", fm.Kind)
	}
	a := &Agent{
		File: file, Name: fm.Name, Description: fm.Description, Model: fm.Model,
		Tools: fm.Tools, Run: fm.Run, Image: fm.Image, Triggers: fm.Triggers,
		FirstSight: fm.FirstSight, ResultLine: fm.ResultLine, Rounds: fm.Rounds,
		Stuck: fm.Stuck, Gate: fm.Gate, Body: body,
	}
	var e []error
	bad := func(format string, args ...any) { e = append(e, fmt.Errorf(format, args...)) }

	if !nameRE.MatchString(a.Name) {
		bad("name %q: lowercase words joined by -", a.Name)
	}
	a.Runtime = core.Runtime(fm.Runtime)
	if a.Runtime == "" {
		a.Runtime = core.RuntimeClaude
	}
	a.Checkout = core.Checkout(fm.Checkout)
	if a.Checkout == "" {
		a.Checkout = core.CheckoutNone
	}
	switch a.Checkout {
	case core.CheckoutNone, core.CheckoutRead, core.CheckoutWrite:
	default:
		bad("checkout must be none, read, or write, got %q", fm.Checkout)
	}
	switch a.Runtime {
	case core.RuntimeClaude:
		if a.Description == "" {
			bad("description is required")
		}
		if len(a.Tools) == 0 {
			bad("tools must list the agent's tools")
		}
		if a.Run != "" {
			bad("run: is for runtime: script")
		}
		if a.ResultLine == "" || len(fm.Ends) == 0 {
			bad("result_line and ends are required: they say how a run ends")
		}
	case core.RuntimeScript:
		if a.Run == "" || strings.HasSuffix(a.Run, ".md") {
			bad("runtime: script needs run: naming its code file")
		}
		if len(a.Tools) > 0 {
			bad("tools apply only to runtime: claude")
		}
	default:
		bad("runtime must be claude or script, got %q", fm.Runtime)
	}
	for i, t := range a.Tools {
		rule, ok := tools[t]
		switch {
		case !ok:
			bad("tool %q is not allowed", t)
		case slices.Index(a.Tools, t) != i:
			bad("tool %s is listed twice", t)
		case rule.needsWriteCheckout && a.Checkout != core.CheckoutWrite:
			bad("tool %s needs checkout: write", t)
		}
	}
	if a.Image != "" && !imageKeyRE.MatchString(a.Image) {
		bad("image must be a key of config.yaml images:, got %q", a.Image)
	}
	if a.Gate != "" && (!strings.HasSuffix(a.Gate, ".md") || strings.Contains(a.Gate, "/")) {
		bad("gate must name a criteria file, got %q", a.Gate)
	}
	if a.Rounds < 0 {
		bad("rounds must not be negative")
	}

	watchEnv := policy.MustEnv(policy.WatchVars...)
	var fields map[string]adapter.Type // the source kind's schema, for old, new, and subject
	if fm.Source != nil {
		fields = a.parseSource(fm, adapters, bad)
	}
	needsSource := func(what string) {
		if a.Source == nil {
			bad("%s needs source:", what)
		}
	}
	for i := range a.Triggers {
		t := &a.Triggers[i]
		if !triggerRE.MatchString(t.Name) || t.Name == FirstSight {
			bad("trigger name %q: lowercase identifier other than %s", t.Name, FirstSight)
		}
		if err := t.Value.CompileFields(watchEnv, true, fields); err != nil {
			bad("triggers.%s: %w", t.Name, err)
		}
	}
	if len(a.Triggers) > 0 {
		needsSource("triggers")
	}
	if !a.FirstSight.IsZero() {
		needsSource("first_sight")
		if err := a.FirstSight.CompileFields(watchEnv, true, fields); err != nil {
			bad("first_sight: %w", err)
		}
	}
	if h := fm.Hold; h != nil {
		needsSource("hold")
		a.Hold = &Hold{For: h.For, Until: h.Until}
		if len(h.For) == 0 {
			bad("hold.for must name the triggers it holds")
		}
		for _, name := range h.For {
			if _, ok := a.Triggers.Get(name); !ok && name != FirstSight {
				bad("hold.for: %q is not a trigger", name)
			}
			if name == FirstSight && a.FirstSight.IsZero() {
				bad("hold.for: first_sight is not defined")
			}
		}
		if h.Until.IsZero() {
			bad("hold.until is required")
		} else if err := a.Hold.Until.CompileFields(watchEnv, true, fields); err != nil {
			bad("hold.until: %w", err)
		}
		if ack := h.Ack; ack != nil {
			re, err := regexp.Compile(ack.Match)
			if err != nil || ack.Match == "" {
				bad("hold.ack.match: want a regular expression, got %q", ack.Match)
			}
			a.checkReaction(ack.Reaction, adapters, bad)
			a.Hold.Ack = &Ack{Match: re, Reaction: ack.Reaction}
		}
	}
	if a.ResultLine != "" && !stateRE.MatchString(a.ResultLine) {
		bad("result_line must be an uppercase word like VERDICT, got %q", a.ResultLine)
	}
	a.Ends = map[string]*End{}
	for _, it := range fm.Ends {
		end := &End{Next: it.Value.Next, Ping: it.Value.Ping, Text: it.Value.Text, If: it.Value.If, Until: it.Value.Until, AfterClose: it.Value.AfterClose, Do: it.Value.Do}
		a.Ends[it.Name] = end
		if !stateRE.MatchString(it.Name) {
			bad("ends: %q is not an uppercase end state", it.Name)
		}
		if end.Next != "" && (!nameRE.MatchString(end.Next) || end.Next == a.Name) {
			bad("ends.%s.next: %q must name another agent", it.Name, end.Next)
		}
		if end.Ping != "" && !pingRE.MatchString(end.Ping) {
			bad("ends.%s.ping: %q is not a ping kind", it.Name, end.Ping)
		}
		if !end.If.IsZero() {
			if err := end.If.CompileFields(watchEnv, true, fields); err != nil {
				bad("ends.%s.if: %w", it.Name, err)
			}
		}
		if end.AfterClose && end.Ping == "" {
			bad("ends.%s.after_close: sends a ping, and there is none", it.Name)
		}
		if end.Text != "" {
			if end.Ping == "" {
				bad("ends.%s.text: is a ping's message, and there is none", it.Name)
			}
			for _, ph := range placeholderRE.FindAllString(end.Text, -1) {
				if !slices.Contains(PingPlaceholders, ph) {
					bad("ends.%s.text: %s is not one of %s", it.Name, ph, strings.Join(PingPlaceholders, ", "))
				}
			}
		}
		if !end.Until.IsZero() {
			if end.Ping == "" {
				bad("ends.%s.until: holds back a ping, and there is none", it.Name)
			} else if err := end.Until.CompileFields(watchEnv, true, fields); err != nil {
				bad("ends.%s.until: %w", it.Name, err)
			}
		}
		if end.Do != "" && adapters != nil {
			acts := EndActions(adapters)
			act, ok := acts[end.Do]
			switch {
			case !ok:
				bad("ends.%s.do: %q is not an end action of an adapter that reported (%s)", it.Name, end.Do, strings.Join(slices.Sorted(maps.Keys(acts)), ", "))
			case a.Source == nil || a.Source.Adapter != act.Adapter || a.Source.Kind != act.Kind:
				bad("ends.%s.do: %s needs a source of kind %s on a %s connection", it.Name, end.Do, act.Kind, act.Adapter)
			}
			end.Action = act
		}
	}
	if len(a.Ends) > 0 && a.ResultLine == "" {
		bad("ends needs result_line")
	}
	if a.Stuck != "" && a.Ends[a.Stuck] == nil {
		bad("stuck: %q is not one of ends", a.Stuck)
	}
	if a.Rounds > 0 && a.Stuck == "" {
		bad("rounds needs stuck: the end state for a subject that hit the cap")
	}
	if len(e) > 0 {
		return a, errors.Join(e...)
	}
	return a, nil
}

// parseSource reads source: and returns its kind's CEL fields for old, new, and
// subject; nil when the kind is unknown, so they stay unchecked and the bad
// source is reported instead. A source: without a connection names an
// adapter's source by its Info.Shorthand option (source: { <option>: <value>,
// ... }): the connection named after that adapter, of the shorthand's kind.
// When the shorthand says so, its subjects are new by nature (a slot is due
// once), so the agent takes no triggers or first_sight, and its first sight is
// its run. Without adapters (a run pod) a source with no connection is taken
// as such a shorthand, unchecked.
func (a *Agent) parseSource(fm frontmatter, adapters Adapters, bad func(string, ...any)) map[string]adapter.Type {
	w := fm.Source
	opts, err := plainData(w.Options)
	if err != nil {
		bad("source: %w", err)
	}
	every := DefaultEvery
	if w.Every != nil {
		every = w.Every.D()
	}
	a.Source = &Source{Connection: w.Connection, Kind: core.SubjectKind(w.Kind),
		Every: every, ClosedWithin: w.ClosedWithin.D()}
	short, sh := shorthand(opts, adapters)
	switch {
	case sh != nil:
		if w.Connection != "" || w.Kind != "" || w.ClosedWithin != 0 {
			bad("source.%s takes no connection, kind, or closed_within", sh.Option)
		}
		a.Source = &Source{Connection: short.Name, Adapter: short.Name, Kind: sh.Kind, Builtin: short.Builtin, Every: every}
		if sh.NoTriggers && (len(fm.Triggers) > 0 || !fm.FirstSight.IsZero()) {
			bad("a %s source runs each subject once, at its first sight; it takes no triggers or first_sight", short.Name)
		}
		if sh.FirstSight {
			a.Triggers = nil
			a.FirstSight = policy.Expr{Source: "true"}
		}
	case adapters == nil && w.Connection == "" && len(opts) > 0:
		// Some adapter's shorthand, which only the controller can tell.
		if len(fm.Triggers) == 0 && fm.FirstSight.IsZero() {
			a.FirstSight = policy.Expr{Source: "true"}
		}
	default:
		if !core.ValidOrigin(w.Connection) {
			bad("source.connection must name a connection, lowercase words joined by -, got %q", w.Connection)
		} else if adapters != nil {
			if a.Source.Adapter = adapters.ForConnection(w.Connection); a.Source.Adapter == "" {
				bad("source.connection %s is named after no adapter that reported (%s): a connection is named <adapter> or <adapter>-<suffix>",
					w.Connection, strings.Join(adapters.Names(), ", "))
			} else if info, err := adapters.Adapter(a.Source.Adapter); err == nil && info.Shorthand != nil {
				bad("source.connection: write source: { %s: ... } with its options for a %s source", info.Shorthand.Option, info.Name)
			}
		}
		if w.ClosedWithin < 0 || w.ClosedWithin.D() > MaxClosedWithin {
			bad("source.closed_within must be between 0 and %s", MaxClosedWithin)
		}
	}
	if every < 10*time.Second {
		bad("source.every must be at least 10s")
	}
	if adapters == nil {
		a.Source.Options = opts
		return nil
	}
	if a.Source.Adapter == "" {
		return nil
	}
	info, err := adapters.Adapter(a.Source.Adapter)
	if err != nil {
		bad("source: %w", err)
		return nil
	}
	schema, ok := info.Kind(a.Source.Kind)
	if !ok {
		kinds := make([]string, len(info.Kinds))
		for i, k := range info.Kinds {
			kinds[i] = string(k.Kind)
		}
		bad("source.kind must be %s, got %q", strings.Join(kinds, " or "), w.Kind)
		return nil
	}
	switch {
	case info.Options != nil:
		resolved, err := info.Options(a.Source.Kind, every, opts)
		for _, p := range errParts(err) {
			bad("source: %w", p)
		}
		if err == nil {
			if a.Source.Options, err = plainData(resolved); err != nil {
				bad("source: adapter %s resolved its options to %w", info.Name, err)
			}
		}
	case len(opts) > 0:
		for _, k := range slices.Sorted(maps.Keys(opts)) {
			bad("source.%s: a %s source takes no %s", k, info.Name, k)
		}
	}
	t := schema.Type()
	return map[string]adapter.Type{policy.VarOld: t, policy.VarNew: t, policy.VarSubject: t}
}

// checkReaction checks hold.ack.reaction against the reactions the source's
// adapter can leave. Without adapters (a run pod) any reaction passes.
func (a *Agent) checkReaction(r string, adapters Adapters, bad func(string, ...any)) {
	if r == "" {
		bad("hold.ack.reaction is required")
		return
	}
	if adapters == nil || a.Source == nil || a.Source.Adapter == "" {
		return
	}
	info, err := adapters.Adapter(a.Source.Adapter)
	switch {
	case err != nil:
		return // parseSource reported it
	case len(info.Reactions) == 0:
		bad("hold.ack: a %s source leaves no reactions", info.Name)
	case !slices.Contains(info.Reactions, r):
		bad("hold.ack.reaction must be one of %s", strings.Join(info.Reactions, " "))
	}
}

// allKinds lists the kinds of every adapter that reported but the built-in
// ones, for a message: "pr or issue".
func allKinds(adapters Adapters) string {
	if adapters == nil {
		return "<kind>"
	}
	var kinds []string
	for _, name := range adapters.Names() {
		info, err := adapters.Adapter(name)
		if err != nil || info.Builtin {
			continue
		}
		for _, k := range info.Kinds {
			if !slices.Contains(kinds, string(k.Kind)) {
				kinds = append(kinds, string(k.Kind))
			}
		}
	}
	if len(kinds) == 0 {
		return "<kind>"
	}
	return strings.Join(kinds, " or ")
}

// shorthand is the adapter whose Info.Shorthand option opts names, and its
// shorthand; nil for none, or without adapters.
func shorthand(opts map[string]any, adapters Adapters) (*adapter.Info, *adapter.Shorthand) {
	if adapters == nil {
		return nil, nil
	}
	for _, name := range adapters.Names() {
		info, err := adapters.Adapter(name)
		if err != nil || info.Shorthand == nil {
			continue
		}
		if _, ok := opts[info.Shorthand.Option]; ok {
			return info, info.Shorthand
		}
	}
	return nil, nil
}

// plainData is v as plain JSON data (YAML's ints become float64, as on the
// wire), so an adapter checks the same options in-process as remotely.
func plainData(v map[string]any) (map[string]any, error) {
	if len(v) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("options that are not plain data: %w", err)
	}
	var out map[string]any
	return out, json.Unmarshal(b, &out)
}

// errParts are err's problems: a joined error's parts, else err itself.
func errParts(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	if err != nil {
		return []error{err}
	}
	return nil
}

// CheckGrant reports the end actions the agent's do: names that its grant does
// not allow; granted says whether the grant lists an action under act:.
func (a *Agent) CheckGrant(granted func(action string) bool) error {
	var e []error
	for _, state := range a.EndStates() {
		if end := a.Ends[state]; end.Do != "" && !granted(end.Action.Grant) {
			e = append(e, fmt.Errorf("%s: ends.%s.do: %s needs %s in the grant's act:", a.File, state, end.Do, end.Action.Grant))
		}
	}
	return errors.Join(e...)
}

// InstallForm is the file as claude --agent sees it: only name, description,
// tools, and model in the frontmatter, and the body unchanged.
func (a *Agent) InstallForm() string {
	n := &yaml.Node{Kind: yaml.MappingNode}
	add := func(k, v string) {
		if v != "" {
			n.Content = append(n.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: k},
				&yaml.Node{Kind: yaml.ScalarNode, Value: v})
		}
	}
	add(installKeys[0], a.Name)
	add(installKeys[1], a.Description)
	add(installKeys[2], strings.Join(a.Tools, ", "))
	add(installKeys[3], a.Model)
	head, _ := yaml.Marshal(n) // a mapping of plain strings always encodes
	return frontPrefix + string(head) + "---\n" + a.Body
}

// UsesSandbox reports whether the run gets the sandbox: sandbox-run is one of the
// Bash helpers and needs code to run.
func (a *Agent) UsesSandbox() bool {
	return a.Runtime == core.RuntimeClaude && slices.Contains(a.Tools, "Bash") && a.Checkout != core.CheckoutNone
}

// Ends in a fixed order, for messages and rendering.
func (a *Agent) EndStates() []string {
	out := make([]string, 0, len(a.Ends))
	for k := range a.Ends {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
