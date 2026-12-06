// Package github is the run pod's GitHub helpers, which an agent calls from
// Bash: jingles-gh and jingles-gh-get (the API through api-proxy), jingles-git
// (git in the worktree), and jingles-push (a bundle api-proxy pushes). None of
// them holds a GitHub token. They are no adapter code: they run in run pods,
// from the engine image, and reach the GitHub adapter only through api-proxy.
// The generic parts are in adapterkit/podkit (the proxy client, exit codes) and
// runner (the worktree checkout).
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
)

// jingles-gh: GitHub's REST and GraphQL APIs through api-proxy, which decides per
// call what the run's grant allows and answers a refusal with its reason. Calls go
// to the run's own connection unless --connection names another.
//
//	jingles-gh [--connection NAME] api METHOD PATH [--input FILE|-]
//	jingles-gh [--connection NAME] api GET PATH --output DEST [--gzip]
//	jingles-gh [--connection NAME] graphql --query QUERY|@FILE [-f NAME=STRING]... [-F NAME=VALUE]...

// GhUsage is printed on any argument jingles-gh does not accept.
const GhUsage = `usage: jingles-gh [--connection NAME] api METHOD /repos/OWNER/REPO/... [--input FILE|-]
       jingles-gh [--connection NAME] api GET PATH --output DEST_IN_WORKTREE [--gzip]
       jingles-gh [--connection NAME] graphql --query QUERY|@FILE [-f NAME=STRING]... [-F NAME=VALUE]...`

var (
	ghMethods  = []string{"GET", "POST", "PATCH", "PUT", "DELETE"}
	ghPathBad  = regexp.MustCompile(`[\s\\#]|://`)
	ghVarName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	errGhUsage = errors.New("bad arguments")
)

// ghGraphQLPath is GraphQL's path under a GitHub connection.
const ghGraphQLPath = "/graphql"

// GhRequest is one parsed jingles-gh call: the connection ("" for the run's own),
// the method and path under it, the body, and where to save the answer (see
// podkit.SaveDest), "" to print it.
type GhRequest struct {
	Conn   string
	Method string
	Path   string
	Body   []byte
	Output string
	Gzip   bool
}

// ParseGhArgs parses jingles-gh's arguments. stdin is read for --input -.
func ParseGhArgs(args []string, stdin io.Reader) (GhRequest, error) {
	conn, args, err := connectionFlag(args)
	if err != nil {
		return GhRequest{}, err
	}
	if len(args) == 0 {
		return GhRequest{}, errGhUsage
	}
	var req GhRequest
	switch args[0] {
	case "api":
		req, err = parseGhAPI(args[1:], stdin)
	case "graphql":
		req, err = parseGhGraphQL(args[1:])
	default:
		return GhRequest{}, errGhUsage
	}
	req.Conn = conn
	return req, err
}

// connectionFlag takes a leading --connection NAME off args.
func connectionFlag(args []string) (string, []string, error) {
	if len(args) == 0 || args[0] != "--connection" {
		return "", args, nil
	}
	if len(args) < 2 || !core.ValidOrigin(args[1]) {
		return "", nil, errors.New("--connection wants a connection name from config.yaml")
	}
	return args[1], args[2:], nil
}

// connection is conn, or the run's own connection when conn is "":
// $JINGLES_CONNECTION, else the run context's subject's.
func connection(conn string) (string, error) {
	if conn != "" {
		return conn, nil
	}
	if c := os.Getenv(core.EnvConnection); c != "" {
		return c, nil
	}
	rc, err := readRunContext()
	if err != nil || rc.Subject.Origin == "" {
		return "", fmt.Errorf("no connection: pass --connection or set $%s", core.EnvConnection)
	}
	return rc.Subject.Origin, nil
}

func parseGhAPI(args []string, stdin io.Reader) (GhRequest, error) {
	if len(args) < 2 {
		return GhRequest{}, errGhUsage
	}
	method, path := strings.ToUpper(args[0]), args[1]
	if !slices.Contains(ghMethods, method) {
		return GhRequest{}, fmt.Errorf("method %s: want one of %s", args[0], strings.Join(ghMethods, " "))
	}
	if err := checkGhPath(path); err != nil {
		return GhRequest{}, err
	}
	req := GhRequest{Method: method, Path: "/" + strings.TrimPrefix(path, "/")}
	var input string
	for rest := args[2:]; len(rest) > 0; rest = rest[1:] {
		switch flag := rest[0]; {
		case flag == "--gzip" && !req.Gzip:
			req.Gzip = true
		case (flag == "--input" && input == "" || flag == "--output" && req.Output == "") && len(rest) > 1 && rest[1] != "":
			if flag == "--input" {
				input = rest[1]
			} else {
				req.Output = rest[1]
			}
			rest = rest[1:]
		default:
			return GhRequest{}, errGhUsage
		}
	}
	switch {
	case req.Output != "" && (method != "GET" || input != ""):
		return GhRequest{}, errors.New("--output saves a GET's answer")
	case req.Gzip && req.Output == "":
		return GhRequest{}, errors.New("--gzip goes with --output")
	case req.Gzip && !strings.HasSuffix(req.Output, ".gz"):
		return GhRequest{}, errors.New("with --gzip the destination ends in .gz")
	}
	if input != "" {
		body, err := readInput(input, stdin)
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
	return GhRequest{Method: "POST", Path: ghGraphQLPath, Body: body}, nil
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
		return podkit.ExitUsage
	}
	conn, err := connection(req.Conn)
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh: %v\n", err)
		return podkit.ExitUsage
	}
	var dest string
	if req.Output != "" {
		if dest, err = podkit.SaveDest(req.Output); err != nil {
			fmt.Fprintf(stderr, "jingles-gh: %v\n", err)
			return podkit.ExitUsage
		}
	}
	c, err := newProxyClient()
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh: %v\n", err)
		return podkit.ExitUsage
	}
	resp, err := c.Do(ctx, req.Method, "/"+conn+req.Path, req.Body)
	if err != nil {
		fmt.Fprintf(stderr, "jingles-gh: %v\n", err)
		return podkit.ExitFailed
	}
	if dest != "" && resp.OK() && resp.Refusal() == nil {
		msg, err := podkit.Save(dest, req.Output, resp.Body, req.Gzip)
		if err != nil {
			fmt.Fprintf(stderr, "jingles-gh: %v\n", err)
			return podkit.ExitFailed
		}
		fmt.Fprintln(stdout, msg)
		return 0
	}
	code := podkit.Report("jingles-gh", resp, stdout, stderr)
	if code == 0 && req.Path == ghGraphQLPath && graphQLErrors(resp.Body) {
		fmt.Fprintln(stderr, "jingles-gh: the GraphQL response has errors")
		return podkit.ExitFailed
	}
	return code
}

func graphQLErrors(body []byte) bool {
	var doc struct {
		Errors []json.RawMessage `json:"errors"`
	}
	return json.Unmarshal(body, &doc) == nil && len(doc.Errors) > 0
}

// newProxyClient is podkit's client with the headers GitHub's API asks for.
func newProxyClient() (*podkit.ProxyClient, error) {
	c, err := podkit.NewProxyClientFromEnv()
	if err != nil {
		return nil, err
	}
	c.Header = http.Header{"Accept": {"application/vnd.github+json"}, "X-Github-Api-Version": {"2022-11-28"}}
	return c, nil
}
