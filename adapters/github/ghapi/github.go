package ghapi

import (
	"context"
	"fmt"
	"net/url"
	"regexp"

	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// maxPages bounds every paginated read the proxy makes for itself.
const maxPages = 10

// getJSON is one GET with the read token, decoded for CEL.
func (p *API) getJSON(ctx context.Context, path string) (any, error) {
	v, _, err := p.getPage(ctx, path)
	return v, err
}

// getPage is getJSON that also returns the Link header's next page, as a path.
func (p *API) getPage(ctx context.Context, path string) (any, string, error) {
	resp, err := p.d.GitHub.REST(ctx, ghcore.RESTRequest{Token: ghcore.TokenRead, Method: "GET", Path: path})
	if err != nil {
		return nil, "", err
	}
	if resp.Status/100 != 2 {
		return nil, "", fmt.Errorf("GET %s: HTTP %d", path, resp.Status)
	}
	v, err := rpc.DecodeJSON(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("GET %s: %v", path, err)
	}
	next, err := nextPage(resp.Header.Get("Link"))
	return v, next, err
}

// getAll follows a list's pages, up to limit of them; more is an error, so a
// decision never rests on part of a list.
func (p *API) getAll(ctx context.Context, path string, limit int) ([]any, error) {
	var all []any
	for page := 1; path != ""; page++ {
		if page > limit {
			return nil, fmt.Errorf("more than %d pages", limit)
		}
		v, next, err := p.getPage(ctx, path)
		if err != nil {
			return nil, err
		}
		items, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("GET %s is not a list", path)
		}
		all = append(all, items...)
		path = next
	}
	return all, nil
}

var nextLinkRE = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// nextPage reads rel="next" from a Link header as a path relative to the API root.
func nextPage(link string) (string, error) {
	m := nextLinkRE.FindStringSubmatch(link)
	if m == nil {
		return "", nil
	}
	u, err := url.Parse(m[1])
	if err != nil {
		return "", fmt.Errorf("bad Link header: %v", err)
	}
	return u.RequestURI(), nil
}

// graphQLData runs a query and returns its data, treating GraphQL errors as errors.
func (p *API) graphQLData(ctx context.Context, token ghcore.Token, query string, vars map[string]any) (map[string]any, error) {
	resp, err := p.d.GitHub.GraphQL(ctx, ghcore.GraphQLRequest{Token: token, Query: query, Variables: vars})
	if err != nil {
		return nil, err
	}
	if resp.Status/100 != 2 {
		return nil, fmt.Errorf("GraphQL: HTTP %d", resp.Status)
	}
	v, err := rpc.DecodeJSON(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("GraphQL: %v", err)
	}
	doc, _ := v.(map[string]any)
	if msg := graphQLError(doc); msg != "" {
		return nil, fmt.Errorf("GraphQL: %s", msg)
	}
	data, ok := doc["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("GraphQL: no data")
	}
	return data, nil
}

// graphQLError is the first error message of a GraphQL response, or "".
func graphQLError(doc map[string]any) string {
	errs, _ := doc["errors"].([]any)
	if len(errs) == 0 {
		return ""
	}
	first, _ := errs[0].(map[string]any)
	if msg, _ := first["message"].(string); msg != "" {
		return msg
	}
	return "an error without a message"
}
