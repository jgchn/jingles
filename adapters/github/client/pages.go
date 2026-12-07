package ghclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// maxPages bounds a pagination loop, so a server that always has a next page
// cannot keep the engine busy.
const maxPages = 1000

// Get GETs path and decodes a 2xx JSON answer into out.
func (c *Client) Get(ctx context.Context, token ghcore.Token, path string, out any) error {
	resp, err := c.REST(ctx, ghcore.RESTRequest{Token: token, Method: http.MethodGet, Path: path})
	if err != nil {
		return err
	}
	if resp.Status/100 != 2 {
		return statusError(http.MethodGet, path, resp)
	}
	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("github: GET %s: %w", path, err)
	}
	return nil
}

// GetAll GETs path and every page its Link headers lead to, and decodes the items
// of each. itemsKey names the array in an object page ("check_runs"); "" means
// each page is the array.
func GetAll[T any](ctx context.Context, c *Client, token ghcore.Token, path, itemsKey string) ([]T, error) {
	var out []T
	_, err := c.pages(ctx, token, path, func(body []byte) error {
		items, err := pageItems(body, itemsKey)
		if err != nil {
			return err
		}
		for _, raw := range items {
			var v T
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// pages GETs path and its next pages, handing each body to each. It reports
// whether every page came from the cache on a 304.
func (c *Client) pages(ctx context.Context, token ghcore.Token, path string, each func([]byte) error) (bool, error) {
	allCached := true
	for n := 0; path != ""; n++ {
		if n == maxPages {
			return false, fmt.Errorf("github: GET %s: more than %d pages", path, maxPages)
		}
		resp, hit, err := c.rest(ctx, ghcore.RESTRequest{Token: token, Method: http.MethodGet, Path: path})
		if err != nil {
			return false, err
		}
		if resp.Status/100 != 2 {
			return false, statusError(http.MethodGet, path, resp)
		}
		allCached = allCached && hit
		if err := each(resp.Body); err != nil {
			return false, fmt.Errorf("github: GET %s: %w", path, err)
		}
		next := nextLink(resp.Header.Get("Link"))
		if next == "" {
			break
		}
		// The token goes only to the API root, wherever a Link points.
		rel, ok := strings.CutPrefix(next, c.base)
		if !ok || !strings.HasPrefix(rel, "/") {
			return false, fmt.Errorf("github: GET %s: next page %q is outside the API", path, next)
		}
		path = rel
	}
	return allCached, nil
}

func pageItems(body []byte, key string) ([]json.RawMessage, error) {
	var items []json.RawMessage
	if key == "" {
		return items, json.Unmarshal(body, &items)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	raw, ok := obj[key]
	if !ok {
		return nil, fmt.Errorf("no %q in the page", key)
	}
	return items, json.Unmarshal(raw, &items)
}

// nextLink is the rel="next" URL of a Link header, or "".
func nextLink(h string) string {
	for _, part := range strings.Split(h, ",") {
		target, params, ok := strings.Cut(part, ";")
		if !ok {
			continue
		}
		target = strings.TrimSpace(target)
		if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
			continue
		}
		for _, p := range strings.Split(params, ";") {
			if strings.TrimSpace(p) == `rel="next"` {
				return target[1 : len(target)-1]
			}
		}
	}
	return ""
}

// Query runs a GraphQL query and decodes its data into out. Errors in the answer
// are a *GraphQLError, even next to partial data.
func (c *Client) Query(ctx context.Context, token ghcore.Token, query string, vars map[string]any, out any) error {
	resp, err := c.GraphQL(ctx, ghcore.GraphQLRequest{Token: token, Query: query, Variables: vars})
	if err != nil {
		return err
	}
	if resp.Status/100 != 2 {
		return statusError(http.MethodPost, "/graphql", resp)
	}
	var doc struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(resp.Body, &doc); err != nil {
		return fmt.Errorf("github: GraphQL: %w", err)
	}
	if len(doc.Errors) > 0 {
		e := &GraphQLError{}
		for _, m := range doc.Errors {
			e.Messages = append(e.Messages, m.Message)
		}
		return e
	}
	if err := json.Unmarshal(doc.Data, out); err != nil {
		return fmt.Errorf("github: GraphQL data: %w", err)
	}
	return nil
}

// PageInfo is a GraphQL connection's pageInfo.
type PageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

// QueryPages runs query once per page of the connection found at path in its data
// (["repository", "pullRequest", "reviewThreads"]), passing the cursor as
// $cursor, and hands each page's nodes to each. The connection must select
// pageInfo { hasNextPage endCursor } and nodes.
func (c *Client) QueryPages(ctx context.Context, token ghcore.Token, query string, vars map[string]any, path []string, each func(nodes json.RawMessage) error) error {
	v := make(map[string]any, len(vars)+1)
	for k, x := range vars {
		v[k] = x
	}
	v["cursor"] = nil
	for n := 0; ; n++ {
		if n == maxPages {
			return fmt.Errorf("github: GraphQL %s: more than %d pages", strings.Join(path, "."), maxPages)
		}
		var data json.RawMessage
		if err := c.Query(ctx, token, query, v, &data); err != nil {
			return err
		}
		for _, name := range path {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
				return fmt.Errorf("github: GraphQL: no %s in the answer", strings.Join(path, "."))
			}
			data = obj[name]
		}
		var conn struct {
			PageInfo *PageInfo       `json:"pageInfo"`
			Nodes    json.RawMessage `json:"nodes"`
		}
		if err := json.Unmarshal(data, &conn); err != nil || conn.PageInfo == nil {
			return fmt.Errorf("github: GraphQL: no %s connection in the answer", strings.Join(path, "."))
		}
		if err := each(conn.Nodes); err != nil {
			return err
		}
		if !conn.PageInfo.HasNextPage {
			return nil
		}
		v["cursor"] = conn.PageInfo.EndCursor
	}
}
