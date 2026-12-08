package ghapi

import (
	"net/http"
	"testing"

	"github.com/jgchn/jingles/adapters/github/ghcore"
)

func TestNameRepoLinks(t *testing.T) {
	const byID = `<https://api.github.com/repositories/999/issues/7/timeline?per_page=100&page=2>; rel="next", ` +
		`<https://api.github.com/repositories/999/issues/7/timeline?per_page=100&page=3>; rel="last"`
	tests := []struct{ link, repo, want string }{
		{byID, "o/r",
			`<https://api.github.com/repos/o/r/issues/7/timeline?per_page=100&page=2>; rel="next", ` +
				`<https://api.github.com/repos/o/r/issues/7/timeline?per_page=100&page=3>; rel="last"`},
		{`<https://api.github.com/repos/o/r/pulls?page=2>; rel="next"`, "o/r", `<https://api.github.com/repos/o/r/pulls?page=2>; rel="next"`},
		{byID, "", byID}, // a read that names no repo (/user/teams) has nothing to name
		{"", "o/r", ""},
	}
	for _, tt := range tests {
		resp := &ghcore.Response{Header: http.Header{}}
		if tt.link != "" {
			resp.Header.Set("Link", tt.link)
		}
		nameRepoLinks(resp, tt.repo)
		if got := resp.Header.Get("Link"); got != tt.want {
			t.Errorf("nameRepoLinks(%q, %q) = %q; want %q", tt.link, tt.repo, got, tt.want)
		}
	}
}
