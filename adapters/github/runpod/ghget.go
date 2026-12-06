package runpod

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// jingles-gh-get API_PATH: one GET of a read endpoint through api-proxy, which
// holds the read token and enforces the grant's read actions. The path checks
// here are today's, so agents and prompts keep working and obvious mistakes fail
// before a call is spent: PR agents read a few endpoints of the watched repos;
// issue agents also read timelines, reactions, lists, contents at any ref, and
// search, on any repo (api-proxy decides which public reads it allows).

// GhGetUsage is printed with every rejection.
const GhGetUsage = "usage: jingles-gh-get [--connection NAME] repos/OWNER/REPO/(pulls|issues|commits|check-runs|contents)/...[?page=N]"

const (
	reName   = `[A-Za-z0-9_.-]+`
	reNum    = `[1-9][0-9]{0,9}`
	reID     = `[1-9][0-9]{0,19}` // check run ids are past 10 digits
	reSHA    = `[0-9a-f]{7,40}`
	rePrefix = `/?repos/(?P<repo>` + reName + `/` + reName + `)/`
	rePaged  = rePrefix + `(?:pulls/` + reNum + `(?:/files|/comments|/reviews)?` +
		`|issues/` + reNum + `(?:/comments)?|commits/` + reSHA + `(?:/check-runs)?` +
		`|check-runs/` + reID + `(?:/annotations)?)`
	reRef  = `[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*`
	reDate = `[0-9]{4}-[0-9]{2}-[0-9]{2}(?:T[0-9]{2}:[0-9]{2}:[0-9]{2}Z)?`
)

// readShape is one route, the query parameters it takes with their patterns, and
// the ones it requires.
type readShape struct {
	route    *regexp.Regexp
	params   map[string]*regexp.Regexp
	required []string
}

func full(re string) *regexp.Regexp { return regexp.MustCompile(`^(?:` + re + `)$`) }

func params(kv ...string) map[string]*regexp.Regexp {
	m := map[string]*regexp.Regexp{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = full(kv[i+1])
	}
	return m
}

var pageParams = []string{"page", `[0-9]{1,4}`, "per_page", `[0-9]{1,3}`}

var prShapes = []readShape{
	{route: full(rePaged), params: params(pageParams...)},
	{route: full(rePrefix + `contents(?:/` + reName + `)+`), params: params("ref", reSHA), required: []string{"ref"}},
}

var issueShapes = []readShape{
	{route: full(rePaged), params: params(pageParams...)},
	{route: full(rePrefix + `issues/(?:` + reNum + `/(?:timeline|reactions)|comments/` + reID + `/reactions)`), params: params(pageParams...)},
	{route: full(rePrefix + `contents(?:/` + reName + `)*`), params: params("ref", reRef)},
	{route: full(rePrefix + `commits`), params: params(append(slices.Clone(pageParams),
		"path", reRef, "sha", reRef, "since", reDate, "until", reDate, "author", reName)...)},
	{route: full(rePrefix + `(?:pulls|issues)`), params: params(append(slices.Clone(pageParams),
		"state", `open|closed|all`,
		"sort", `created|updated|popularity|long-running|comments`,
		"direction", `asc|desc`,
		"base", reRef,
		"labels", `[A-Za-z0-9_.:,+-]+`,
		"since", reDate)...)},
	{route: full(`/?repos/(?P<repo>` + reName + `/` + reName + `)`), params: params()},
	{route: full(`/?search/(?:issues|code|commits)`), params: params(append(slices.Clone(pageParams),
		"q", `[A-Za-z0-9_./:+,"-]{1,256}`, "sort", `[a-z-]+`, "order", `asc|desc`)...), required: []string{"q"}},
}

var (
	prChars    = regexp.MustCompile(`[^A-Za-z0-9_./?=&-]`)
	issueChars = regexp.MustCompile(`[^A-Za-z0-9_./?=&:+,"-]`)
	repoQual   = regexp.MustCompile(`(?i)repo:([^+\s]+)`)
)

// GhGetCheck returns why path is not an allowed read for a PR or issue agent, or
// "". public names the repo outside the watched ones it reads, or "search" for a
// search not scoped to watched repos; "" when it reads a watched repo only.
// Nil repos are unknown: any repo passes as watched.
func GhGetCheck(path string, repos []string, issue bool) (reason, public string) {
	chars, shapes := prChars, prShapes
	if issue {
		chars, shapes = issueChars, issueShapes
	}
	if chars.MatchString(path) { // no %, backslash, #, or whitespace
		return "unexpected characters", ""
	}
	route, query, hasQuery := strings.Cut(path, "?")
	if hasQuery && query == "" {
		return "empty query", ""
	}
	for _, seg := range strings.Split(route, "/") {
		if seg == "." || seg == ".." {
			return "path traversal", ""
		}
	}
	type param struct{ k, v string }
	var ps []param
	var keys []string
	if query != "" {
		for _, p := range strings.Split(query, "&") {
			k, v, _ := strings.Cut(p, "=")
			ps = append(ps, param{k, v})
			keys = append(keys, k)
		}
	}
	for _, s := range shapes {
		m := s.route.FindStringSubmatch(route)
		if m == nil {
			continue
		}
		if len(slices.Compact(slices.Sorted(slices.Values(keys)))) != len(keys) {
			return "unsupported query", ""
		}
		for _, p := range ps {
			re, ok := s.params[p.k]
			if !ok || !re.MatchString(p.v) {
				return "unsupported query", ""
			}
		}
		var missing []string
		for _, r := range s.required {
			if !slices.Contains(keys, r) {
				missing = append(missing, r)
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			return "missing ?" + strings.Join(missing, "&") + "=", ""
		}
		i := s.route.SubexpIndex("repo")
		if i < 0 { // search: public unless every repo: qualifier is a watched repo
			var q string
			for _, p := range ps {
				if p.k == "q" {
					q = p.v
				}
			}
			scopes := repoQual.FindAllStringSubmatch(q, -1)
			scoped := len(scopes) > 0
			for _, sc := range scopes {
				if !slices.ContainsFunc(repos, func(r string) bool { return strings.EqualFold(r, sc[1]) }) {
					scoped = false
				}
			}
			if scoped {
				return "", ""
			}
			return "", "search"
		}
		repo := m[i]
		if repos == nil || slices.Contains(repos, repo) {
			return "", ""
		}
		if !issue {
			return "repo " + repo + " is not watched", ""
		}
		return "", repo
	}
	return "not an allowed endpoint", ""
}

// readRunContext reads $JINGLES_RUN_CONTEXT.
func readRunContext() (core.RunContext, error) {
	var rc core.RunContext
	path := os.Getenv(core.EnvRunContext)
	if path == "" {
		return rc, fmt.Errorf("$%s is not set", core.EnvRunContext)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return rc, err
	}
	return rc, json.Unmarshal(b, &rc)
}

// repos are connection conn's repos as the run context's config holds them:
// the subject's connection's alone, so another connection's are unknown (nil),
// and GhGetCheck leaves which repos it reads to api-proxy.
func repos(rc core.RunContext, conn string) []string {
	if conn != rc.Subject.Origin {
		return nil
	}
	list, _ := rc.Config["repos"].([]any)
	out := []string{}
	for _, r := range list {
		if s, ok := r.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// GhGetMain is jingles-gh-get; it returns the exit code.
func GhGetMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flag, args, err := connectionFlag(args)
	if err != nil || len(args) != 1 {
		fmt.Fprintln(stderr, GhGetUsage)
		return podkit.ExitUsage
	}
	rc, err := readRunContext()
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh-get: %v\n", err)
		return podkit.ExitUsage
	}
	conn, err := connection(flag)
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh-get: %v\n", err)
		return podkit.ExitUsage
	}
	if reason, _ := GhGetCheck(args[0], repos(rc, conn), rc.Kind == ghcore.KindIssue); reason != "" {
		fmt.Fprintf(stderr, "jingles-gh-get: rejected (%s). %s\n", reason, GhGetUsage)
		return podkit.ExitUsage
	}
	c, err := newProxyClient()
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh-get: %v\n", err)
		return podkit.ExitUsage
	}
	resp, err := c.Do(ctx, http.MethodGet, "/"+conn+"/"+strings.TrimPrefix(args[0], "/"), nil)
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh-get: %v\n", err)
		return podkit.ExitFailed
	}
	return podkit.Report("jingles-gh-get", resp, stdout, stderr)
}
