// Package policy is the one CEL environment behind triggers, grant subjects, holds,
// ends, action predicates, and scopes, plus the Jingles marker those expressions
// rely on. Expressions are compiled once, when their file is loaded, and evaluated
// with a deadline; anything but a clean true from a predicate is a no.
package policy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/ext"
	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/internal/adapter"
)

// Variables the engine provides. Fetch results and let bindings of a scope are
// added by name on top of RequestVars.
const (
	VarOld         = "old"          // the subject's previous snapshot (null at first sight)
	VarNew         = "new"          // its current snapshot
	VarSubject     = "subject"      // the snapshot the decision is about
	VarRequest     = "request"      // the normalized api-proxy request
	VarRun         = "run"          // id, agent, head_sha, pushed
	VarMe          = "me"           // the owner's login
	VarConfig      = "config"       // values from config.yaml
	VarLastVersion = "last_version" // the subject's version at this agent's last successful run on it
	VarHeldFor     = "held_for"     // how long the current hold has lasted
	VarLastEnd     = "last_end"     // end state of this agent's last successful run on the subject, or ""
	VarNow         = "now"          // when the expression is evaluated, for ages such as an ask's
	// VarWatchedSince is when this agent first watched the subject's repo, so a
	// first sight can tell a subject new since then from the backlog it found.
	VarWatchedSince = "watched_since"
	// VarEnds is every agent's last successful run on the subject, by agent name:
	// {end, version}, so one agent can act on another's verdict (pr-handoff on the
	// reviewer's READY).
	VarEnds = "ends"
)

// Variable sets for each place an expression can appear.
var (
	// SubjectVars: a grant's subjects:.
	SubjectVars = []string{VarSubject, VarMe, VarConfig}
	// WatchVars: triggers, first_sight, hold.until, and ends if:.
	WatchVars = []string{VarOld, VarNew, VarSubject, VarMe, VarConfig, VarLastVersion, VarHeldFor, VarLastEnd, VarNow, VarEnds, VarWatchedSince}
	// RequestVars: action when: and scope expressions.
	RequestVars = []string{VarRequest, VarSubject, VarRun, VarMe, VarConfig}
)

// DefaultTimeout bounds an evaluation whose context has no deadline. CEL always
// terminates, but a comprehension over a large fetch can still take a while.
const DefaultTimeout = time.Second

// costLimit caps the work one evaluation may do, independent of wall time.
const costLimit = 10_000_000

const markedFn = "@marked" // '@' keeps it out of reach of expression authors

var builtinTypes = map[string]*cel.Type{
	VarMe:          cel.StringType,
	VarLastVersion: cel.StringType,
	VarHeldFor:     cel.DurationType,
	VarLastEnd:     cel.StringType,
	VarNow:         cel.TimestampType,
	VarEnds:        cel.MapType(cel.StringType, cel.DynType),

	VarWatchedSince: cel.TimestampType,
}

// IsBuiltinVar reports whether name is one of the engine's variables, which a
// scope's fetches and lets may not shadow.
func IsBuiltinVar(name string) bool {
	switch name {
	case VarOld, VarNew, VarSubject, VarRequest, VarRun, VarMe, VarConfig, VarLastVersion, VarHeldFor, VarLastEnd, VarNow, VarWatchedSince:
		return true
	}
	return false
}

// Env compiles expressions that may use a fixed set of variables.
type Env struct {
	env  *cel.Env
	vars []string
}

var (
	envMu    sync.Mutex
	envCache = map[string]*Env{}
)

// NewEnv returns the environment declaring vars (and always me, which marked()
// reads). Variables other than the engine's typed ones are dyn. Environments are
// cached, since config reloads build the same few many times.
func NewEnv(vars ...string) (*Env, error) {
	vs := slices.Clone(vars)
	if !slices.Contains(vs, VarMe) {
		vs = append(vs, VarMe)
	}
	slices.Sort(vs)
	vs = slices.Compact(vs)
	key := strings.Join(vs, ",")

	envMu.Lock()
	defer envMu.Unlock()
	if e, ok := envCache[key]; ok {
		return e, nil
	}
	opts := []cel.EnvOption{
		ext.Strings(),
		cel.CrossTypeNumericComparisons(true),
		cel.Macros(cel.GlobalMacro("marked", 1, expandMarked)),
		cel.Function(markedFn, cel.Overload("marked_dyn_string",
			[]*cel.Type{cel.DynType, cel.StringType}, cel.BoolType,
			cel.BinaryBinding(marked))),
	}
	for _, v := range vs {
		t := builtinTypes[v]
		if t == nil {
			t = cel.DynType
		}
		opts = append(opts, cel.Variable(v, t))
	}
	ce, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, err
	}
	e := &Env{env: ce, vars: vs}
	envCache[key] = e
	return e, nil
}

// MustEnv is NewEnv for the fixed variable sets, which cannot fail.
func MustEnv(vars ...string) *Env {
	e, err := NewEnv(vars...)
	if err != nil {
		panic(err)
	}
	return e
}

// expandMarked turns marked(x) into @marked(x, me), so the function needs no
// state of its own and one compiled program serves every owner.
func expandMarked(eh cel.MacroExprFactory, _ ast.Expr, args []ast.Expr) (ast.Expr, *cel.Error) {
	return eh.NewCall(markedFn, args[0], eh.NewIdent(VarMe)), nil
}

// CompileError is an expression that does not parse or type-check.
type CompileError struct {
	Expr   string
	Detail string
}

func (e *CompileError) Error() string { return fmt.Sprintf("CEL %q: %s", e.Expr, e.Detail) }

// Program is a compiled expression.
type Program struct {
	src  string
	prg  cel.Program
	bool bool // checked to return a bool
}

func (p *Program) String() string { return p.src }

// Compile compiles src to a program returning any type.
func (e *Env) Compile(src string) (*Program, error) { return e.compile(src, false, nil) }

// CompileBool compiles src and requires it to return a bool (or dyn, checked when
// it runs).
func (e *Env) CompileBool(src string) (*Program, error) { return e.compile(src, true, nil) }

func (e *Env) compile(src string, wantBool bool, fields map[string]adapter.Type) (*Program, error) {
	if strings.TrimSpace(src) == "" {
		return nil, &CompileError{Expr: src, Detail: "empty expression"}
	}
	checked, iss := e.env.Compile(src)
	if iss.Err() != nil {
		return nil, &CompileError{Expr: src, Detail: iss.Err().Error()}
	}
	if err := checkFields(checked, fields); err != nil {
		return nil, &CompileError{Expr: src, Detail: err.Error()}
	}
	if wantBool {
		t := checked.OutputType()
		if !t.IsExactType(cel.BoolType) && !t.IsExactType(cel.DynType) {
			return nil, &CompileError{Expr: src, Detail: fmt.Sprintf("must be a bool, is %s", t)}
		}
	}
	prg, err := e.env.Program(checked,
		cel.EvalOptions(cel.OptOptimize),
		cel.InterruptCheckFrequency(100),
		cel.CostLimit(costLimit))
	if err != nil {
		return nil, &CompileError{Expr: src, Detail: err.Error()}
	}
	return &Program{src: src, prg: prg, bool: wantBool}, nil
}

// Eval runs p over vars. Values may be plain Go (maps, slices, strings, ints,
// time.Time, time.Duration) or results of earlier evaluations.
func (p *Program) Eval(ctx context.Context, vars map[string]any) (ref.Val, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultTimeout)
		defer cancel()
	}
	out, _, err := p.prg.ContextEval(ctx, vars)
	if err != nil {
		return nil, fmt.Errorf("CEL %q: %w", p.src, err)
	}
	return out, nil
}

// Bool runs a predicate. Any error, including a non-bool result, comes back as
// false with the error, so callers that refuse on false refuse on errors too.
func (p *Program) Bool(ctx context.Context, vars map[string]any) (bool, error) {
	out, err := p.Eval(ctx, vars)
	if err != nil {
		return false, err
	}
	b, ok := out.(types.Bool)
	if !ok {
		return false, fmt.Errorf("CEL %q: returned %s, not a bool", p.src, out.Type())
	}
	return bool(b), nil
}

// Strings converts a CEL list of strings, such as a judge's input, to Go.
func Strings(v ref.Val) ([]string, error) {
	out, err := v.ConvertToNative(reflect.TypeOf([]string(nil)))
	if err != nil {
		return nil, err
	}
	return out.([]string), nil
}

// Native converts a CEL value to plain Go (maps, slices, and scalars), for fetch
// variables and audit records.
func Native(v ref.Val) (any, error) {
	switch v.Type() {
	case types.NullType:
		return nil, nil
	case types.MapType:
		m, err := v.ConvertToNative(reflect.TypeOf(map[string]any(nil)))
		if err != nil {
			return nil, err
		}
		return m, nil
	case types.ListType:
		l, err := v.ConvertToNative(reflect.TypeOf([]any(nil)))
		if err != nil {
			return nil, err
		}
		return l, nil
	}
	return v.Value(), nil
}

// Expr is a CEL expression in a config or agent file: a YAML string, compiled
// when its file is validated.
type Expr struct {
	Source string
	prog   *Program
}

func (e *Expr) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: a CEL expression must be a string", n.Line)
	}
	e.Source = n.Value
	e.prog = nil
	return nil
}

// IsZero is true when the expression was not given.
func (e *Expr) IsZero() bool { return e == nil || e.Source == "" }

// Compile compiles the expression in env; wantBool requires a predicate.
func (e *Expr) Compile(env *Env, wantBool bool) error {
	p, err := env.compile(e.Source, wantBool, nil)
	if err != nil {
		return err
	}
	e.prog = p
	return nil
}

// CompileFields is Compile, also requiring every field the expression selects on
// a variable of fields (old, new, subject) to be in that variable's schema.
func (e *Expr) CompileFields(env *Env, wantBool bool, fields map[string]adapter.Type) error {
	p, err := env.compile(e.Source, wantBool, fields)
	if err != nil {
		return err
	}
	e.prog = p
	return nil
}

// Program is the compiled expression, or nil before Compile.
func (e *Expr) Program() *Program { return e.prog }

var errNotCompiled = errors.New("expression not compiled")

// Bool evaluates a compiled predicate; see Program.Bool.
func (e *Expr) Bool(ctx context.Context, vars map[string]any) (bool, error) {
	if e.prog == nil {
		return false, fmt.Errorf("CEL %q: %w", e.Source, errNotCompiled)
	}
	return e.prog.Bool(ctx, vars)
}

// Eval evaluates a compiled expression; see Program.Eval.
func (e *Expr) Eval(ctx context.Context, vars map[string]any) (ref.Val, error) {
	if e.prog == nil {
		return nil, fmt.Errorf("CEL %q: %w", e.Source, errNotCompiled)
	}
	return e.prog.Eval(ctx, vars)
}

// marked is marked(comment) from DESIGN Part 5: true when the comment's author is
// me and its body, or its review's body, ends with a Jingles marker line. Since
// Jingles posts as me, the author alone cannot tell its comments from mine; the
// marker can, and only api-proxy writes markers. Null, or anything that is not
// an object, is false.
func marked(comment, me ref.Val) ref.Val {
	who, _ := me.(types.String)
	if who == "" || !strings.EqualFold(authorLogin(comment), string(who)) {
		return types.False
	}
	if _, ok := TrailingMarker(str(field(comment, "body"))); ok {
		return types.True
	}
	if _, ok := TrailingMarker(str(field(field(comment, "pullRequestReview"), "body"))); ok {
		return types.True
	}
	return types.False
}

// authorLogin reads GraphQL's author.login or REST's user.login.
func authorLogin(c ref.Val) string {
	if login := str(field(field(c, "author"), "login")); login != "" {
		return login
	}
	return str(field(field(c, "user"), "login"))
}

func field(v ref.Val, key string) ref.Val {
	m, ok := v.(traits.Mapper)
	if !ok {
		return nil
	}
	out, found := m.Find(types.String(key))
	if !found {
		return nil
	}
	return out
}

func str(v ref.Val) string {
	s, _ := v.(types.String)
	return string(s)
}
