package podkit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProxyResponseRefusal(t *testing.T) {
	for _, tc := range []struct {
		status  int
		body    string
		refused bool
	}{
		{403, `{"refused":"pr.approve needs green CI"}`, true},
		{409, `{"refused":"the head moved","action":"pr.push"}`, true},
		{403, `{"message":"API rate limit exceeded"}`, false}, // the upstream's own 403
		{404, `{"refused":"x"}`, false},
		{403, `not json`, false},
		{403, `{"refused":""}`, false},
	} {
		r := &ProxyResponse{Status: tc.status, Body: []byte(tc.body)}
		if got := r.Refusal() != nil; got != tc.refused {
			t.Errorf("%d %s: refusal %v", tc.status, tc.body, got)
		}
	}
}

func TestDoSendsCallerHeader(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer srv.Close()
	c := &ProxyClient{BaseURL: srv.URL, Token: "tok", HTTP: srv.Client(), Header: http.Header{"Accept": {"application/x-test"}, "Authorization": {"spoofed"}}}
	if _, err := c.Do(context.Background(), "POST", "/x", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if got.Get("Accept") != "application/x-test" || got.Get("Authorization") != "Bearer tok" || got.Get("Content-Type") != "application/json" {
		t.Errorf("headers: %v", got)
	}
	if c.Header.Get("Authorization") != "spoofed" {
		t.Error("Do changed the caller's Header")
	}
}
