package markers

import (
	"context"
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/policy"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

func TestParseMarker(t *testing.T) {
	tests := []struct {
		line string
		want Marker
		ok   bool
	}{
		{"<!-- pr-reviewer run=12 call=3 sha=" + sha + " -->", Marker{Agent: "pr-reviewer", Run: 12, Call: 3, SHA: sha}, true},
		{"  <!-- issue-reviewer run=7 call=1 -->  ", Marker{Agent: "issue-reviewer", Run: 7, Call: 1}, true},
		// Today's formats.
		{"<!-- pr-reviewer sha=" + sha + " draft=42 -->", Marker{Agent: "pr-reviewer", SHA: sha, Draft: 42}, true},
		{"<!-- pr-fixer run=5 reply=0 -->", Marker{Agent: "pr-fixer", Run: 5}, true},
		{"<!-- pr-fixer run=5 reply=2 -->", Marker{Agent: "pr-fixer", Run: 5, Reply: 2}, true},
		{"<!-- pr-fixer run=5 -->", Marker{Agent: "pr-fixer", Run: 5}, true},
		{"<!-- issue-implementer run=9 -->", Marker{Agent: "issue-implementer", Run: 9}, true},
		// Not markers.
		{"<!-- todo -->", Marker{}, false},
		{"<!-- note x=1 -->", Marker{}, false},
		{"<!-- pr-reviewer sha=" + sha + " -->", Marker{}, false}, // no run or draft
		{"<!-- pr-fixer run=0 -->", Marker{}, false},
		{"<!-- pr-fixer run=05 -->", Marker{}, false},
		{"<!-- pr-fixer run=+5 -->", Marker{}, false},
		{"<!-- pr-fixer run=5 run=6 -->", Marker{}, false},
		{"<!-- pr-reviewer run=1 sha=abc -->", Marker{}, false},
		{"<!-- pr-reviewer run=1 sha=" + strings.ToUpper(sha) + " -->", Marker{}, false},
		{"<!--pr-fixer run=5-->", Marker{}, false},
		{"text <!-- pr-fixer run=5 -->", Marker{}, false},
		{"", Marker{}, false},
	}
	for _, tt := range tests {
		got, ok := ParseMarker(tt.line)
		if ok != tt.ok || got != tt.want {
			t.Errorf("ParseMarker(%q) = %+v, %v; want %+v, %v", tt.line, got, ok, tt.want, tt.ok)
		}
	}
}

func TestMarkerRoundTrip(t *testing.T) {
	for _, m := range []Marker{
		{Agent: "pr-reviewer", Run: 1, Call: 2, SHA: sha},
		{Agent: "issue-reviewer", Run: 3, Call: 1},
	} {
		got, ok := ParseMarker(m.String())
		if !ok || got != m {
			t.Errorf("round trip of %+v: got %+v, %v", m, got, ok)
		}
	}
	if s := (Marker{Agent: "pr-reviewer", Run: 1, Call: 2, SHA: sha}).String(); s != "<!-- pr-reviewer run=1 call=2 sha="+sha+" -->" {
		t.Errorf("String() = %q", s)
	}
}

func TestTrailingMarker(t *testing.T) {
	m := "<!-- pr-fixer run=5 -->"
	tests := []struct {
		body string
		ok   bool
	}{
		{"Fixed.\n\n" + m, true},
		{"Fixed.\r\n\r\n" + m + "\r\n\n  ", true},
		{m, true},
		{m + "\nthen I added this", false},
		{"Fixed. " + m, false},
		{"", false},
	}
	for _, tt := range tests {
		if _, ok := TrailingMarker(tt.body); ok != tt.ok {
			t.Errorf("TrailingMarker(%q) = %v, want %v", tt.body, ok, tt.ok)
		}
	}
}

func TestStripComments(t *testing.T) {
	tests := map[string]string{
		"a <!-- x --> b":                  "a  b",
		"a <!-<!-- -->- x --> b":          "a  x  b", // removing one joins a new one
		"<!-- pr-fixer run=1 -->":         "",
		"stray --> and <!-- unterminated": "stray  and  unterminated",
		"multi <!--\nline\n--> end":       "multi  end",
		"plain":                           "plain",
	}
	for in, want := range tests {
		if got := StripComments(in); got != want {
			t.Errorf("StripComments(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWithMarker(t *testing.T) {
	m := Marker{Agent: "pr-fixer", Run: 4, Call: 1}
	got := WithMarker("Done <!-- pr-reviewer run=1 call=1 -->\n", m)
	if want := "Done\n\n" + m.String(); got != want {
		t.Errorf("WithMarker = %q, want %q", got, want)
	}
	if got := WithMarker("<!-- only -->", m); got != m.String() {
		t.Errorf("WithMarker of an empty body = %q", got)
	}
}

func evalBool(t *testing.T, vars []string, src string, in map[string]any) (bool, error) {
	t.Helper()
	p, err := policy.MustEnv(vars...).CompileBool(src)
	if err != nil {
		t.Fatalf("compile %q: %v", src, err)
	}
	return p.Bool(context.Background(), in)
}

func TestMarked(t *testing.T) {
	marker := "<!-- pr-reviewer run=1 call=1 sha=" + sha + " -->"
	gql := func(login, body, reviewBody string) map[string]any {
		c := map[string]any{"author": map[string]any{"login": login}, "body": body}
		if reviewBody != "" {
			c["pullRequestReview"] = map[string]any{"body": reviewBody}
		}
		return c
	}
	tests := []struct {
		name string
		c    any
		want bool
	}{
		{"mine with marker", gql("jgchn", "Please fix.\n\n"+marker, ""), true},
		{"login case differs", gql("JGChn", "x\n"+marker, ""), true},
		{"marker on the review", gql("jgchn", "inline text", "Summary\n\n"+marker), true},
		{"legacy reviewer marker", gql("jgchn", "x\n<!-- pr-reviewer sha="+sha+" draft=3 -->", ""), true},
		{"mine without marker", gql("jgchn", "I wrote this myself", ""), false},
		{"marker not last", gql("jgchn", marker+"\nedited later", ""), false},
		{"someone else's marker", gql("mallory", "x\n"+marker, ""), false},
		{"REST user.login", map[string]any{"user": map[string]any{"login": "jgchn"}, "body": "x\n" + marker}, true},
		{"ghost author", map[string]any{"author": nil, "body": "x\n" + marker}, false},
		{"null body", map[string]any{"author": map[string]any{"login": "jgchn"}, "body": nil}, false},
		{"null", nil, false},
		{"not an object", "jgchn", false},
	}
	for _, tt := range tests {
		got, err := evalBool(t, []string{"c"}, "marked(c)", map[string]any{"c": tt.c, "me": "jgchn"})
		if err != nil || got != tt.want {
			t.Errorf("%s: marked = %v, %v; want %v", tt.name, got, err, tt.want)
		}
	}
	got, err := evalBool(t, []string{"c"}, "marked(c)", map[string]any{"c": gql("", "x\n"+marker, ""), "me": ""})
	if err != nil || got {
		t.Errorf("empty me: marked = %v, %v; want false", got, err)
	}
}

func TestMarkedCannotBeCalledWithAnotherOwner(t *testing.T) {
	if _, err := policy.MustEnv("c").CompileBool(`@marked(c, "mallory")`); err == nil {
		t.Error("the internal function compiled from an expression")
	}
	if _, err := policy.MustEnv("c").CompileBool(`marked(c, "mallory")`); err == nil {
		t.Error("marked with two arguments compiled")
	}
}
