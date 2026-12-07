package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	// Helpers read config.yaml through $JINGLES_CONFIG; give every test one.
	dir, err := os.MkdirTemp("", "runner-config")
	if err != nil {
		panic(err)
	}
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("owner: jgchn\nconnections: { fake: { adapter: fake, scope: ["+testRepo+"] } }\nllm: { base_url: \"https://litellm.test\" }\n"+
		"images: { agent: img, sandbox: img }\n"), 0o644)
	os.Setenv("JINGLES_CONFIG", cfg)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
