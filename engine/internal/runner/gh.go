package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
		b, err := os.ReadFile(path)
		return string(b), err
	}
	return v, nil
}

func readInput(name string, stdin io.Reader) ([]byte, error) {
	if name == "-" {
		return io.ReadAll(stdin)
	}
	return os.ReadFile(name)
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
