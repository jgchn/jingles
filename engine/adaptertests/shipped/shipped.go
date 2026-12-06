// Package shipped assembles a test's config.yaml from what ships, in deploy's
// order: engine/deploy/settings.yaml's agent settings and a connection of each
// built-in adapter, as configure writes them, then the test's own settings
// (which may override them), then every config/agents/grants/*.yaml.
package shipped

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/adaptertests/all"
)

// Root is the repo root.
var Root = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}()

// AgentsDir holds the shipped agent files and grants.
var AgentsDir = filepath.Join(Root, "config", "agents")

// Config is cfg between the shipped agent settings and the shipped grants, then
// extra, each a YAML document merged into the ones before: mappings key by key,
// any other value replacing the one before.
func Config(t testing.TB, cfg string, extra ...string) []byte {
	t.Helper()
	settings := doc(t, read(t, filepath.Join(Root, "engine", "deploy", "settings.yaml")))
	root := &yaml.Node{Kind: yaml.MappingNode}
	if v := lookup(settings, "agent_settings"); v != nil {
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "agent_settings"}, v)
	}
	Merge(root, doc(t, Builtins()))
	Merge(root, doc(t, cfg))
	files, err := filepath.Glob(filepath.Join(AgentsDir, "grants", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no grants files: %v", err)
	}
	for _, f := range files {
		Merge(root, doc(t, read(t, f)))
	}
	for _, e := range extra {
		Merge(root, doc(t, e))
	}
	block(root)
	b, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Builtins is config.yaml's connection of each built-in adapter, named after
// it, as configure writes them.
func Builtins() string {
	out := "connections:\n"
	for _, info := range all.Infos {
		if info.Builtin {
			out += "  " + info.Name + ": { adapter: " + info.Name + " }\n"
		}
	}
	return out
}

// Merge merges src into dst, mappings key by key; any other value replaces the
// one before.
func Merge(dst, src *yaml.Node) {
	for i := 0; i+1 < len(src.Content); i += 2 {
		k, v := src.Content[i], src.Content[i+1]
		if d := lookup(dst, k.Value); d != nil && d.Kind == yaml.MappingNode && v.Kind == yaml.MappingNode {
			Merge(d, v)
			continue
		}
		replaced := false
		for j := 0; j+1 < len(dst.Content); j += 2 {
			if dst.Content[j].Value == k.Value {
				dst.Content[j+1], replaced = v, true
			}
		}
		if !replaced {
			dst.Content = append(dst.Content, k, v)
		}
	}
}

// block writes n in block style: a flow mapping that block mappings were merged
// into would not marshal to valid YAML.
func block(n *yaml.Node) {
	n.Style &^= yaml.FlowStyle
	for _, c := range n.Content {
		block(c)
	}
}

func lookup(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func read(t testing.TB, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// doc is text's top mapping; an empty document is an empty one.
func doc(t testing.TB, text string) *yaml.Node {
	t.Helper()
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(text), &n); err != nil {
		t.Fatal(err)
	}
	if len(n.Content) == 0 {
		return &yaml.Node{Kind: yaml.MappingNode}
	}
	return n.Content[0]
}
