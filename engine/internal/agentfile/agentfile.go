// Package agentfile parses and validates agent files: Markdown with YAML
// frontmatter, where kind: agent marks an agent and the engine keys say when it
// runs and how it ends. Files without frontmatter are criteria (gate and judge
// criteria, shared prompt parts). An agent set is every file of one agents
// ConfigMap.
package agentfile

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/policy"
	"github.com/jgchn/jingles/engine/internal/yamlutil"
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
	Watch       *Watch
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

// Watch says which subjects the agent's triggers look at.
// MaxClosedWithin bounds watch.closed_within, so the closed listing stays short.
const MaxClosedWithin = 90 * 24 * time.Hour

type Watch struct {
	Subject      core.SubjectKind
	Every        time.Duration
	IgnoreChecks string // a config.yaml key listing checks to leave out of ci
	// ClosedWithin also watches subjects closed this recently: their triggers run
	// on them (a reopen request, say). Zero means open subjects only.
	ClosedWithin time.Duration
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
	Ping string // send one alert of this kind per head
	If   policy.Expr
}

// FirstSight is the name hold.for uses for the first_sight expression.
const FirstSight = "first_sight"

// DefaultEvery is a watch's poll interval when it names none.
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
	Watch       *watchYAML                  `yaml:"watch"`
	Triggers    yamlutil.Named[policy.Expr] `yaml:"triggers"`
	FirstSight  policy.Expr                 `yaml:"first_sight"`
	Hold        *holdYAML                   `yaml:"hold"`
	ResultLine  string                      `yaml:"result_line"`
	Ends        yamlutil.Named[endYAML]     `yaml:"ends"`
	Rounds      int                         `yaml:"rounds"`
	Stuck       string                      `yaml:"stuck"`
	Gate        string                      `yaml:"gate"`
}

type watchYAML struct {
	Subject      string             `yaml:"subject"`
	Every        *yamlutil.Duration `yaml:"every"`
	IgnoreChecks string             `yaml:"ignore_checks"`
	ClosedWithin yamlutil.Duration  `yaml:"closed_within"`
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
	Next string      `yaml:"next"`
	Ping string      `yaml:"ping"`
	If   policy.Expr `yaml:"if"`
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
//   - Bash: only the in-pod helpers (jingles-gh-get, jingles-gh, jingles-git,
//     jingles-push, sandbox-run), never raw gh, git, or curl.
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
var grantKeys = []string{"subjects", "repos", "read", "act", "grant", "grants", "scopes", "actions", "images"}

// installKeys are the only frontmatter keys claude --agent sees, as today.
var installKeys = []string{"name", "description", "tools", "model"}

var (
	nameRE           = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	triggerRE        = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	stateRE          = regexp.MustCompile(`^[A-Z][A-Z_]*$`)
	pingRE           = regexp.MustCompile(`^[a-z][a-z_]*$`)
	keyRE            = regexp.MustCompile(`^[a-z_]+(\.[a-z_]+)*$`)
	imageKeyRE       = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	importRE         = regexp.MustCompile(`(?m)^[ \t]*@\S`) // Claude Code's import syntax
	reactions        = []string{"+1", "-1", "laugh", "confused", "heart", "hooray", "rocket", "eyes"}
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
func Parse(file, text string) (*Agent, error) {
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
	if w := fm.Watch; w != nil {
		a.Watch = &Watch{Subject: core.SubjectKind(w.Subject), Every: DefaultEvery, IgnoreChecks: w.IgnoreChecks,
			ClosedWithin: w.ClosedWithin.D()}
		if !a.Watch.Subject.Valid() {
			bad("watch.subject must be pr or issue, got %q", w.Subject)
		}
		if w.Every != nil {
			a.Watch.Every = w.Every.D()
		}
		if a.Watch.Every < 10*time.Second {
			bad("watch.every must be at least 10s")
		}
		if w.IgnoreChecks != "" && !keyRE.MatchString(w.IgnoreChecks) {
			bad("watch.ignore_checks must be a config.yaml key, got %q", w.IgnoreChecks)
		}
		if w.ClosedWithin < 0 || w.ClosedWithin.D() > MaxClosedWithin {
			bad("watch.closed_within must be between 0 and %s", MaxClosedWithin)
		}
	}
	needsWatch := func(what string) {
		if a.Watch == nil {
			bad("%s needs watch:", what)
		}
	}
	for i := range a.Triggers {
		t := &a.Triggers[i]
		if !triggerRE.MatchString(t.Name) || t.Name == FirstSight {
			bad("trigger name %q: lowercase identifier other than %s", t.Name, FirstSight)
		}
		if err := t.Value.Compile(watchEnv, true); err != nil {
			bad("triggers.%s: %w", t.Name, err)
		}
	}
	if len(a.Triggers) > 0 {
		needsWatch("triggers")
	}
	if !a.FirstSight.IsZero() {
		needsWatch("first_sight")
		if err := a.FirstSight.Compile(watchEnv, true); err != nil {
			bad("first_sight: %w", err)
		}
	}
	if h := fm.Hold; h != nil {
		needsWatch("hold")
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
		} else if err := a.Hold.Until.Compile(watchEnv, true); err != nil {
			bad("hold.until: %w", err)
		}
		if ack := h.Ack; ack != nil {
			re, err := regexp.Compile(ack.Match)
			if err != nil || ack.Match == "" {
				bad("hold.ack.match: want a regular expression, got %q", ack.Match)
			}
			if !slices.Contains(reactions, ack.Reaction) {
				bad("hold.ack.reaction must be one of %s", strings.Join(reactions, " "))
			}
			a.Hold.Ack = &Ack{Match: re, Reaction: ack.Reaction}
		}
	}
	if a.ResultLine != "" && !stateRE.MatchString(a.ResultLine) {
		bad("result_line must be an uppercase word like VERDICT, got %q", a.ResultLine)
	}
	a.Ends = map[string]*End{}
	for _, it := range fm.Ends {
		end := &End{Next: it.Value.Next, Ping: it.Value.Ping, If: it.Value.If}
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
			if err := end.If.Compile(watchEnv, true); err != nil {
				bad("ends.%s.if: %w", it.Name, err)
			}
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
