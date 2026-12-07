package ghclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapters/github/ghcore"
)

func TestGetAllFollowsLinks(t *testing.T) {
	f := newFake(t, nil)
	f.set("/items?per_page=2", jsonBody([]int{1, 2}, "Link", `<`+f.srv.URL+`/items?per_page=2&page=2>; rel="next", <`+f.srv.URL+`/items?per_page=2&page=3>; rel="last"`))
	f.set("/items?per_page=2&page=2", jsonBody([]int{3}, "Link", `<`+f.srv.URL+`/items?per_page=2&page=1>; rel="prev"`))
	c := newClient(t, f)
	got, err := GetAll[int](context.Background(), c.Client, ghcore.TokenRead, "/items?per_page=2", "")
	if err != nil || len(got) != 3 || got[2] != 3 {
		t.Errorf("GetAll = %v, %v", got, err)
	}
}

func TestGetAllItemsKey(t *testing.T) {
	f := newFake(t, map[string]any{"/runs": map[string]any{"total_count": 1, "check_runs": []map[string]any{{"id": 4}}}})
	c := newClient(t, f)
	got, err := GetAll[idOnly](context.Background(), c.Client, ghcore.TokenRead, "/runs", "check_runs")
	if err != nil || len(got) != 1 || got[0].ID != 4 {
		t.Errorf("GetAll = %v, %v", got, err)
	}
	if _, err := GetAll[idOnly](context.Background(), c.Client, ghcore.TokenRead, "/runs", "workflow_runs"); err == nil {
		t.Error("a missing items key was accepted")
	}
}

type idOnly struct {
	ID int64 `json:"id"`
}

func TestGetAllRefusesForeignLinks(t *testing.T) {
	f := newFake(t, map[string]any{"/items": jsonBody([]int{1}, "Link", `<https://evil.example/items?page=2>; rel="next"`)})
	c := newClient(t, f)
	if _, err := GetAll[int](context.Background(), c.Client, ghcore.TokenRead, "/items", ""); err == nil || !strings.Contains(err.Error(), "outside the API") {
		t.Errorf("err = %v", err)
	}
	if f.count("/items") != 1 {
		t.Error("followed a foreign link")
	}
}

func TestNextLink(t *testing.T) {
	for h, want := range map[string]string{
		"": "",
		`<https://api.github.com/x?page=2>; rel="next"`:                                                "https://api.github.com/x?page=2",
		`<https://api.github.com/x?page=1>; rel="prev", <https://api.github.com/x?page=3>; rel="next"`: "https://api.github.com/x?page=3",
		`<https://api.github.com/x?page=9>; rel="last"`:                                                "",
		`garbage; rel="next"`: "",
	} {
		if got := nextLink(h); got != want {
			t.Errorf("nextLink(%q) = %q, want %q", h, got, want)
		}
	}
}

func TestQuerySurfacesErrors(t *testing.T) {
	f := newFake(t, map[string]any{"/graphql": map[string]any{
		"data":   map[string]any{"node": nil},
		"errors": []map[string]any{{"message": "Resource not accessible by integration"}, {"message": "second"}},
	}})
	c := newClient(t, f)
	var out any
	err := c.Query(context.Background(), ghcore.TokenRead, "query { node(id: \"x\") { id } }", nil, &out)
	var ge *GraphQLError
	if !errors.As(err, &ge) || len(ge.Messages) != 2 || !strings.Contains(err.Error(), "not accessible") {
		t.Errorf("err = %v", err)
	}

	f.set("/graphql", status(http.StatusBadGateway))
	var se *StatusError
	if err := c.Query(context.Background(), ghcore.TokenRead, "query { viewer { login } }", nil, &out); !errors.As(err, &se) || se.Status != 502 {
		t.Errorf("err = %v", err)
	}
	if n := f.count("/graphql"); n != 2 {
		t.Errorf("GraphQL POSTs = %d, want 2 (no retries)", n)
	}
}

func TestQueryPages(t *testing.T) {
	var cursors []any
	f := newFake(t, map[string]any{"/graphql": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&req)
		cursors = append(cursors, req.Variables["cursor"])
		page := map[string]any{"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"}, "nodes": []int{1, 2}}
		if req.Variables["cursor"] == "c1" {
			page = map[string]any{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}, "nodes": []int{3}}
		}
		jsonBody(map[string]any{"data": map[string]any{"repository": map[string]any{"things": page}}})(w, r)
	})})
	c := newClient(t, f)
	var got []int
	err := c.QueryPages(context.Background(), ghcore.TokenRead, "q", map[string]any{"owner": "o"}, []string{"repository", "things"}, func(raw json.RawMessage) error {
		var nodes []int
		err := json.Unmarshal(raw, &nodes)
		got = append(got, nodes...)
		return err
	})
	if err != nil || len(got) != 3 || len(cursors) != 2 || cursors[0] != nil || cursors[1] != "c1" {
		t.Errorf("QueryPages = %v, %v, cursors %v", got, err, cursors)
	}

	// A missing connection (say, no such PR) is an error, not an empty list.
	f.set("/graphql", map[string]any{"data": map[string]any{"repository": map[string]any{"things": nil}}})
	if err := c.QueryPages(context.Background(), ghcore.TokenRead, "q", nil, []string{"repository", "things"}, func(json.RawMessage) error { return nil }); err == nil {
		t.Error("a missing connection was accepted")
	}
}
