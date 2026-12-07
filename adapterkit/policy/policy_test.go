package policy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func evalBool(t *testing.T, vars []string, src string, in map[string]any) (bool, error) {
	t.Helper()
	p, err := MustEnv(vars...).CompileBool(src)
	if err != nil {
		t.Fatalf("compile %q: %v", src, err)
	}
	return p.Bool(context.Background(), in)
}

func TestCompileErrors(t *testing.T) {
	tests := []struct {
		vars []string
		src  string
	}{
		{WatchVars, "old.version !="},              // syntax
		{WatchVars, "request.body.event == 1"},     // request is not a watch variable
		{SubjectVars, "held_for > duration('1m')"}, // nor held_for a subject one
		{WatchVars, "held_for > 5"},                // type error
		{WatchVars, "last_end > 5"},                // last_end is a string
		{WatchVars, "now > 5"},                     // and now a timestamp
		{RequestVars, "last_end == 'READY'"},       // neither is a request variable
		{WatchVars, "new.version"},                 // fine as an expression, not a predicate? dyn: allowed
		{WatchVars, "'x'"},                         // a string is not a bool
		{WatchVars, ""},
		{WatchVars, "unknown_fn(new)"},
	}
	for _, tt := range tests {
		_, err := MustEnv(tt.vars...).CompileBool(tt.src)
		if tt.src == "new.version" {
			if err != nil {
				t.Errorf("%q: dyn result should compile, got %v", tt.src, err)
			}
			continue
		}
		var ce *CompileError
		if !errors.As(err, &ce) {
			t.Errorf("%q: want a CompileError, got %v", tt.src, err)
		}
	}
}

func TestBoolRefusesOnErrors(t *testing.T) {
	vars := map[string]any{"request": map[string]any{"body": map[string]any{}}, "me": "jgchn"}
	tests := []struct {
		src  string
		want bool
		err  bool
	}{
		{`!has(request.body.event) || request.body.event == "COMMENT"`, true, false},
		{`request.body.event == "APPROVE"`, false, true}, // missing key is an error
		{`request.body`, false, true},                    // dyn that is not a bool
	}
	for _, tt := range tests {
		got, err := evalBool(t, RequestVars, tt.src, vars)
		if got != tt.want || (err != nil) != tt.err {
			t.Errorf("%q = %v, %v; want %v, err %v", tt.src, got, err, tt.want, tt.err)
		}
	}
}

func TestWatchTypes(t *testing.T) {
	old := map[string]any{"version": "a", "last_requested_at": time.Unix(100, 0).UTC()}
	nu := map[string]any{"version": "a", "last_requested_at": time.Unix(200, 0).UTC(), "ci": map[string]any{"state": "none"}}
	in := map[string]any{"old": old, "new": nu, "held_for": 6 * time.Minute, "last_version": "b", "me": "jgchn",
		"last_end": "READY", "now": time.Unix(400, 0).UTC()}
	for src, want := range map[string]bool{
		"new.last_requested_at > old.last_requested_at":        true,
		`new.ci.state == "none" && held_for >= duration("5m")`: true,
		"new.version != last_version":                          true,
		`last_end in ["READY", "REJECT"]`:                      true,
		`now - new.last_requested_at >= duration("200s")`:      true,
		`now - new.last_requested_at > duration("200s")`:       false,
		"old.version != new.version":                           false,
		`"Ab".lowerAscii() == "ab"`:                            true,
		`'Nit: rename'.matches('(?i)^\\s*\\**\\s*nit\\b')`:     true,
	} {
		got, err := evalBool(t, WatchVars, src, in)
		if err != nil || got != want {
			t.Errorf("%q = %v, %v; want %v", src, got, err, want)
		}
	}
}

func TestDeadline(t *testing.T) {
	p, err := MustEnv("xs").CompileBool("xs.all(a, xs.all(b, xs.all(c, a + b + c >= 0)))")
	if err != nil {
		t.Fatal(err)
	}
	xs := make([]any, 400)
	for i := range xs {
		xs[i] = int64(i)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if ok, err := p.Bool(ctx, map[string]any{"xs": xs, "me": ""}); ok || err == nil {
		t.Errorf("want a refusal past the deadline or cost limit, got %v, %v", ok, err)
	}
}

func TestStringsAndNative(t *testing.T) {
	p, err := MustEnv("said").Compile("said.map(c, c.body)")
	if err != nil {
		t.Fatal(err)
	}
	v, err := p.Eval(context.Background(), map[string]any{"me": "", "said": []any{
		map[string]any{"body": "yes"}, map[string]any{"body": "sure"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Strings(v)
	if err != nil || strings.Join(got, ",") != "yes,sure" {
		t.Errorf("Strings = %v, %v", got, err)
	}
	n, err := Native(v)
	if l, ok := n.([]any); err != nil || !ok || len(l) != 2 {
		t.Errorf("Native = %#v, %v", n, err)
	}
}

// Uses names the variables an expression reads, not the functions it calls.
func TestUses(t *testing.T) {
	p, err := MustEnv(WatchVars...).CompileBool(`last_end != "" && now - last_run_at >= duration("24h")`)
	if err != nil {
		t.Fatal(err)
	}
	for v, want := range map[string]bool{VarLastRunAt: true, VarNow: true, VarLastEnd: true, VarNew: false, "duration": false} {
		if p.Uses(v) != want {
			t.Errorf("Uses(%q) = %v, want %v", v, !want, want)
		}
	}
}
