package runner

import (
	"os"
	"path/filepath"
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
		{403, `{"message":"API rate limit exceeded"}`, false}, // GitHub's own 403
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

func TestMain(m *testing.M) {
	// Helpers read config.yaml through $JINGLES_CONFIG; give every test one.
	dir, err := os.MkdirTemp("", "runner-config")
	if err != nil {
		panic(err)
	}
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("owner: jgchn\nconnections: { github: { adapter: github, repos: ["+testRepo+"] } }\nllm: { base_url: \"https://litellm.test\" }\n"+
		"images: { agent: img, sandbox: img }\n"), 0o644)
	os.Setenv("JINGLES_CONFIG", cfg)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
