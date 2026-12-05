package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
)

// jingles-gh: GitHub's REST and GraphQL APIs through api-proxy, which decides per
// call what the run's grant allows and answers a refusal with its reason.
//
//	jingles-gh api METHOD PATH [--input FILE|-]
//	jingles-gh graphql --query QUERY|@FILE [-f NAME=STRING]... [-F NAME=VALUE]...

// GhUsage is printed on any argument jingles-gh does not accept.
const GhUsage = `usage: jingles-gh api METHOD /repos/OWNER/REPO/... [--input FILE|-]
       jingles-gh graphql --query QUERY|@FILE [-f NAME=STRING]... [-F NAME=VALUE]...`

var (
	ghMethods  = []string{"GET", "POST", "PATCH", "PUT", "DELETE"}
	ghPathBad  = regexp.MustCompile(`[\s\\#]|://`)
	ghVarName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	errGhUsage = errors.New("bad arguments")
)

// GhRequest is one parsed jingles-gh call: the method and path under api-proxy,
// and the body.
type GhRequest struct {
	Method string
	Path   string
	Body   []byte
}

// ParseGhArgs parses jingles-gh's arguments. stdin is read for --input -.
func ParseGhArgs(args []string, stdin io.Reader) (GhRequest, error) {
	if len(args) == 0 {
		return GhRequest{}, errGhUsage
	}
	switch args[0] {
	case "api":
		return parseGhAPI(args[1:], stdin)
	case "graphql":
		return parseGhGraphQL(args[1:])
	}
	return GhRequest{}, errGhUsage
}

func parseGhAPI(args []string, stdin io.Reader) (GhRequest, error) {
	if len(args) != 2 && len(args) != 4 {
		return GhRequest{}, errGhUsage
	}
	method, path := strings.ToUpper(args[0]), args[1]
	if !slices.Contains(ghMethods, method) {
		return GhRequest{}, fmt.Errorf("method %s: want one of %s", args[0], strings.Join(ghMethods, " "))
	}
	if err := checkGhPath(path); err != nil {
		return GhRequest{}, err
	}
	req := GhRequest{Method: method, Path: core.ProxyGitHubPrefix + "/" + strings.TrimPrefix(path, "/")}
	if len(args) == 4 {
		if args[2] != "--input" {
			return GhRequest{}, errGhUsage
		}
		body, err := readInput(args[3], stdin)
		if err != nil {
			return GhRequest{}, err
		}
		if !json.Valid(body) {
			return GhRequest{}, errors.New("--input is not JSON")
		}
		req.Body = body
	}
	return req, nil
}

// checkGhPath keeps the path a GitHub API path, so it cannot reach api-proxy's
// other endpoints. api-proxy decides what it may do.
func checkGhPath(path string) error {
	p := strings.TrimPrefix(path, "/")
	route, _, _ := strings.Cut(p, "?")
	switch {
	case p == "" || ghPathBad.MatchString(path) || strings.HasPrefix(p, "/"):
		return fmt.Errorf("path %q: want an API path like /repos/OWNER/REPO/...", path)
	case route == "graphql":
		return errors.New("use jingles-gh graphql for GraphQL")
	}
	for _, seg := range strings.Split(route, "/") {
		if seg == "." || seg == ".." || strings.Contains(strings.ToLower(seg), "%2e") || strings.Contains(strings.ToLower(seg), "%2f") {
			return fmt.Errorf("path %q: no dot segments or encoded slashes", path)
		}
	}
	return nil
}

func parseGhGraphQL(args []string) (GhRequest, error) {
	var query string
	vars := map[string]any{}
	for i := 0; i < len(args); i += 2 {
		if i+1 >= len(args) {
			return GhRequest{}, errGhUsage
		}
		flag, val := args[i], args[i+1]
		switch flag {
		case "--query":
			if query != "" {
				return GhRequest{}, errors.New("--query given twice")
			}
			q, err := readArg(val)
			if err != nil {
				return GhRequest{}, err
			}
			query = q
		case "-f", "-F":
			name, v, ok := strings.Cut(val, "=")
			if !ok || !ghVarName.MatchString(name) {
				return GhRequest{}, fmt.Errorf("%s %q: want NAME=VALUE", flag, val)
			}
			if _, dup := vars[name]; dup {
				return GhRequest{}, fmt.Errorf("variable %s given twice", name)
			}
			if flag == "-f" {
				vars[name] = v
			} else {
				typed, err := typedValue(v)
				if err != nil {
					return GhRequest{}, err
				}
				vars[name] = typed
			}
		default:
			return GhRequest{}, errGhUsage
		}
	}
	if strings.TrimSpace(query) == "" {
		return GhRequest{}, errors.New("--query is required")
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return GhRequest{}, err
	}
	return GhRequest{Method: "POST", Path: core.ProxyGraphQLPath, Body: body}, nil
}

// typedValue is gh's -F: true, false, null, and integers become JSON values,
// @FILE reads a file, and anything else stays a string.
func typedValue(v string) (any, error) {
	switch v {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null":
		return nil, nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n, nil
	}
	return readArg(v)
}

// readArg is v, or the contents of the file v names with a leading @.
func readArg(v string) (string, error) {
	if path, ok := strings.CutPrefix(v, "@"); ok {
		b, err := readRunFile(path)
		return string(b), err
	}
	return v, nil
}

func readInput(name string, stdin io.Reader) ([]byte, error) {
	if name == "-" {
		return io.ReadAll(stdin)
	}
	return readRunFile(name)
}

// readRunFile reads a file an agent named: only under the run dir or the
// worktree, with symlinks resolved, and never in the run token's dir, so the token
// cannot ride a request to api-proxy, which audits and may quote what it gets.
func readRunFile(name string) ([]byte, error) {
	path, err := resolved(name)
	if err != nil {
		return nil, err
	}
	if tok := os.Getenv(core.EnvTokenFile); tok != "" {
		if dir, err := resolved(filepath.Dir(tok)); err == nil && within(path, dir) {
			return nil, fmt.Errorf("%s is in the run token's directory", name)
		}
	}
	ok := false
	for _, env := range []string{core.EnvRunDir, core.EnvWorktree} {
		if root := os.Getenv(env); root != "" {
			if dir, err := resolved(root); err == nil && within(path, dir) {
				ok = true
			}
		}
	}
	if !ok {
		return nil, fmt.Errorf("%s is not under $%s or $%s", name, core.EnvRunDir, core.EnvWorktree)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// A link swapped in after the check still cannot open the token itself.
	if tok := os.Getenv(core.EnvTokenFile); tok != "" {
		fi, err1 := f.Stat()
		ti, err2 := os.Stat(tok)
		if err1 != nil || (err2 == nil && os.SameFile(fi, ti)) {
			return nil, fmt.Errorf("%s is the run token", name)
		}
	}
	return io.ReadAll(f)
}

func resolved(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// within reports whether path is dir or inside it; both are resolved and clean.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// GhMain is jingles-gh; it returns the exit code.
func GhMain(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	req, err := ParseGhArgs(args, stdin)
	if err != nil {
		if !errors.Is(err, errGhUsage) {
			fmt.Fprintf(stderr, "jingles-gh: %v\n", err)
		}
		fmt.Fprintln(stderr, GhUsage)
		return ExitUsage
	}
	c, err := NewProxyClientFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh: %v\n", err)
		return ExitUsage
	}
	resp, err := c.Do(ctx, req.Method, req.Path, req.Body)
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh: %v\n", err)
		return ExitFailed
	}
	code := report("jingles-gh", resp, stdout, stderr)
	if code == 0 && req.Path == core.ProxyGraphQLPath && graphQLErrors(resp.Body) {
		fmt.Fprintln(stderr, "jingles-gh: the GraphQL response has errors")
		return ExitFailed
	}
	return code
}

func graphQLErrors(body []byte) bool {
	var doc struct {
		Errors []json.RawMessage `json:"errors"`
	}
	return json.Unmarshal(body, &doc) == nil && len(doc.Errors) > 0
}
