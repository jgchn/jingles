// Package ghconf is a GitHub connection's actions: and scopes: in config.yaml:
// each action's REST and GraphQL routes (or the built-in behind it), and each
// scope's fetches, lets, allow, judge, and verify. The core carries them as
// written (adapter.Connection.Actions and Scopes); this package parses, checks,
// and compiles them, for the adapter's Info.Actions at load and for its API when
// a connection opens.
package ghconf

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/policy"
	"github.com/jgchn/jingles/adapterkit/yamlutil"
)

// Vocabulary is a connection's actions and scopes, parsed and compiled.
type Vocabulary struct {
	Actions map[string]*Action
	Scopes  map[string]*Scope
}

// Check is the adapter's Info.Actions: it parses and checks d and returns what
// the core checks grants against.
func Check(d adapter.Definitions) (adapter.Vocabulary, error) {
	v, err := parse(d, true)
	if err != nil {
		return adapter.Vocabulary{}, err
	}
	return v.Specs(), nil
}

// Parse is connection c's vocabulary, which Check passed at load. It does not
// check verify's images, which only config.yaml names.
func Parse(c adapter.Connection) (*Vocabulary, error) {
	return parse(adapter.Definitions{
		Actions: c.Actions, Scopes: c.Scopes, Secrets: slices.Sorted(maps.Keys(c.Secrets)), Values: c.Values,
	}, false)
}

func parse(d adapter.Definitions, images bool) (*Vocabulary, error) {
	var e errs
	v := &Vocabulary{Actions: map[string]*Action{}, Scopes: map[string]*Scope{}}
	for _, name := range slices.Sorted(maps.Keys(d.Actions)) {
		path := "actions." + name
		a := &Action{}
		if err := yamlutil.Decode(d.Actions[name], a); err != nil {
			e.wrap(path, err)
			continue
		}
		validateAction(path, name, a, &e)
		v.Actions[name] = a
	}
	for _, name := range slices.Sorted(maps.Keys(d.Scopes)) {
		path := "scopes." + name
		s := &Scope{}
		if err := yamlutil.Decode(d.Scopes[name], s); err != nil {
			e.wrap(path, err)
			continue
		}
		v.validateScope(path, name, s, d, images, &e)
		v.Scopes[name] = s
	}
	if len(e) > 0 {
		// Joined, so the core can lead each problem with the connection's path.
		return nil, errors.Join(e...)
	}
	return v, nil
}

// TargetRepo is the grant entry target of a GitHub action and a scope's target:
// on the subject's connection the subject's repo, off it the connection's repos.
const TargetRepo = "repo"

// Specs is the vocabulary as the core sees it.
func (v *Vocabulary) Specs() adapter.Vocabulary {
	out := adapter.Vocabulary{Actions: map[string]adapter.ActionSpec{}, Scopes: map[string]adapter.ScopeSpec{}}
	for name, a := range v.Actions {
		// Any entry may reach the subject's repo (target: repo).
		reach := "anywhere in the subject's repo"
		if a.IsRead() {
			reach = "any number in the subject's repo"
		}
		spec := adapter.ActionSpec{Read: a.IsRead(), Targets: map[string]string{TargetRepo: reach}}
		if a.Token == TokenPublic {
			spec.Reach = "public repos outside the watched ones, any number"
		}
		out.Actions[name] = spec
	}
	for name, s := range v.Scopes {
		out.Scopes[name] = adapter.ScopeSpec{Target: s.Target}
	}
	return out
}

// Builtin is the one action behind built-in b, or "" with the number of actions
// that are when that is not one.
func (v *Vocabulary) Builtin(b string) (string, int) {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(v.Actions)) {
		if v.Actions[name].Builtin == b {
			names = append(names, name)
		}
	}
	if len(names) != 1 {
		return "", len(names)
	}
	return names[0], 1
}

// Action is one resource.action of the vocabulary.
type Action struct {
	REST       []RESTRoute    `yaml:"rest"`
	GraphQL    []GraphQLRoute `yaml:"graphql"`
	BodyFields []string       `yaml:"body_fields"` // fields that get markers, e.g. comments[].body
	Builtin    string         `yaml:"builtin"`     // review-delivery, push, or create-ref
	// RedirectHosts are hosts a read may follow redirects to (Actions logs).
	RedirectHosts []string `yaml:"redirect_hosts"`
	// RedirectBody is what a redirected read passes on: tail (the default) keeps
	// a log's end, where the error is; whole passes a file (an Actions artifact)
	// as it is, refused when it is over the cap any read has.
	RedirectBody string `yaml:"redirect_body"`
	// Token public makes a read go out with the public token (anonymous when none
	// is configured) to a repo outside the watched ones, any number in it: public
	// data, which no write and no read of a watched repo ever reaches this way.
	Token string `yaml:"token"`
}

// TokenPublic is the one value of an action's token:.
const TokenPublic = "public"

// The values of an action's redirect_body:.
const (
	RedirectTail  = "tail"
	RedirectWhole = "whole"
)

// KeepsTail reports whether a read of a keeps only the end of what it reads.
func (a *Action) KeepsTail() bool {
	return len(a.RedirectHosts) > 0 && a.RedirectBody != RedirectWhole
}

// Built-ins: the hardened paths behind some actions.
const (
	BuiltinReviewDelivery = "review-delivery"
	BuiltinPush           = "push"
	BuiltinCreateRef      = "create-ref"
)

// IsRead reports whether the action only reads: GETs and GraphQL queries, no
// built-in. Reads go in a grant's read:, everything else in act:.
func (a *Action) IsRead() bool {
	if a.Builtin != "" || (len(a.REST) == 0 && len(a.GraphQL) == 0) {
		return false
	}
	for _, r := range a.REST {
		if r.Method != "GET" {
			return false
		}
	}
	for _, g := range a.GraphQL {
		if g.Query == "" {
			return false
		}
	}
	return true
}

// RESTRoute matches REST requests by method, path, and a predicate over the body.
type RESTRoute struct {
	Method  string      `yaml:"method"`
	Path    string      `yaml:"path"` // with {repo}, {number}, {id} placeholders
	When    policy.Expr `yaml:"when"`
	Require []string    `yaml:"require"` // body fields that must be present
}

// GraphQLRoute matches one top-level mutation (or, for reads, query) field.
type GraphQLRoute struct {
	Mutation string      `yaml:"mutation"`
	Query    string      `yaml:"query"`
	When     policy.Expr `yaml:"when"`
	// Node maps input variables holding node ids to the type they must resolve to.
	Node map[string]string `yaml:"node"`
}

// Scope narrows an action: read-only fetches, then CEL over them and the request.
type Scope struct {
	Fetch  yamlutil.Named[Fetch]       `yaml:"fetch"` // in order; each may use the ones before it
	Let    yamlutil.Named[policy.Expr] `yaml:"let"`   // in order, after the fetches
	Allow  policy.Expr                 `yaml:"allow"`
	Judge  *Judge                      `yaml:"judge"`
	Inputs map[string]string           `yaml:"inputs"` // name to shape, for verify
	Verify *Verify                     `yaml:"verify"`
	// Target is what calls under this scope may reach when the grant is off the
	// subject's connection (repo); without it, such a write is refused at load.
	Target string `yaml:"target"`
}

// Fetch is one read: exactly one of GraphQL, REST, Audit, or Snapshot.
type Fetch struct {
	GraphQL string `yaml:"graphql"`
	// REST is "GET /path", whose {placeholders} are CEL over what came before.
	REST     string      `yaml:"rest"`
	Audit    *AuditFetch `yaml:"audit"`
	Snapshot string      `yaml:"snapshot"` // ci or subject
	// IgnoreChecks names a config key listing checks the ci snapshot leaves out.
	IgnoreChecks string                 `yaml:"ignore_checks"`
	Vars         map[string]policy.Expr `yaml:"vars"`
	Paginate     Paginate               `yaml:"paginate"`
	RetryWhile   *RetryWhile            `yaml:"retry_while"`
}

// Snapshot fetch kinds.
const (
	SnapshotCI      = "ci"
	SnapshotSubject = "subject"
)

// AuditFetch reads the engine's audit log, for example the agent's own latest
// comment that mentioned someone.
type AuditFetch struct {
	Agent    policy.Expr `yaml:"agent"`
	Action   string      `yaml:"action"`
	Mentions policy.Expr `yaml:"mentions"`
	Latest   bool        `yaml:"latest"`
}

// RetryWhile re-runs a fetch while Expr holds, for lazily computed fields like
// mergeable.
type RetryWhile struct {
	Expr  policy.Expr       `yaml:"expr"`
	Times int               `yaml:"times"`
	Every yamlutil.Duration `yaml:"every"`
}

// Judge is one LLM call with no tools, run only after allow holds.
type Judge struct {
	SkipIf   policy.Expr `yaml:"skip_if"`
	Criteria string      `yaml:"criteria"` // a criteria file in the agents ConfigMap
	Input    policy.Expr `yaml:"input"`
}

// Verify runs a script in a sandbox pod; its exit code is the answer.
type Verify struct {
	Image  string `yaml:"image"` // a key of images:
	Script string `yaml:"script"`
}

// InputShapes are verify's input shapes: values are passed as env vars only
// after they match.
var InputShapes = map[string]bool{"sha": true, "int": true, "login": true}

// Paginate is `true` (follow a REST list's Link pages) or a list of GraphQL
// connection names to page through.
type Paginate struct {
	All         bool
	Connections []string
}

func (p *Paginate) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Decode(&p.All)
	case yaml.SequenceNode:
		return n.Decode(&p.Connections)
	}
	return fmt.Errorf("line %d: paginate is true or a list of connections", n.Line)
}

// errs collects problems with their paths, so one load reports all of them.
type errs []error

func (e *errs) add(path, format string, args ...any) {
	*e = append(*e, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
}

func (e *errs) wrap(path string, err error) {
	if err != nil {
		*e = append(*e, fmt.Errorf("%s: %w", path, err))
	}
}
