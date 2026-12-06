// Package shipped is what ships for GitHub, as deploy assembles it: a test's
// config.yaml between engine/deploy/settings.yaml's agent settings and every
// config/agents/grants/*.yaml, and the agent files in config/agents, each cut
// to its GitHub parts. What ships for other adapters, and what combines them,
// is tested in integration.
package shipped

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.yaml.in/yaml/v3"

	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/harness"
)

// Root is the repo root.
var Root = func() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..")
}()

// AgentsDir holds the shipped agent files and grants.
var AgentsDir = filepath.Join(Root, "config", "agents")

// Config is cfg between the shipped agent settings and the shipped grants, then
// extra, each a YAML document merged into the ones before: mappings key by key,
// any other value replacing the one before. Only GitHub connections are kept,
// with the grants on them: an agent with none left is dropped.
func Config(t testing.TB, cfg string, extra ...string) []byte {
	t.Helper()
	settings := doc(t, read(t, filepath.Join(Root, "engine", "deploy", "settings.yaml")))
	root := &yaml.Node{Kind: yaml.MappingNode}
	if v := lookup(settings, "agent_settings"); v != nil {
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "agent_settings"}, v)
	}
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
	gitHubOnly(root)
	block(root)
	b, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// AgentFiles are the files in AgentsDir, as the agents ConfigMap holds them,
// less the agent files whose source is not on the github connection.
func AgentFiles(t testing.TB) map[string]string {
	t.Helper()
	es, err := os.ReadDir(AgentsDir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range es {
		if e.IsDir() {
			continue
		}
		text := read(t, filepath.Join(AgentsDir, e.Name()))
		if filepath.Ext(e.Name()) == ".md" {
			// Parsed with no adapters, a source keeps the connection it names.
			if a, err := harness.ParseAgent(e.Name(), text, nil); err == nil && a.Source != nil && a.Source.Connection != ghadapter.Name {
				continue
			}
		}
		files[e.Name()] = text
	}
	return files
}

// AgentFile is one shipped agent file.
func AgentFile(t testing.TB, name string) string {
	t.Helper()
	return read(t, filepath.Join(AgentsDir, name))
}

// gitHubOnly drops root's connections of other adapters, the grants on them,
// and alerts sent through one.
func gitHubOnly(root *yaml.Node) {
	gh := map[string]bool{}
	if conns := lookup(root, "connections"); conns != nil {
		conns.Content = filter(conns.Content, func(name string, v *yaml.Node) bool {
			a := lookup(v, "adapter")
			gh[name] = a != nil && a.Value == ghadapter.Name
			return gh[name]
		})
	}
	if agents := lookup(root, "agents"); agents != nil {
		agents.Content = filter(agents.Content, func(_ string, g *yaml.Node) bool {
			g.Content = filter(g.Content, func(conn string, _ *yaml.Node) bool { return gh[conn] })
			return len(g.Content) > 0
		})
	}
	if a := lookup(root, "alerts"); a != nil {
		if c := lookup(a, "connection"); c != nil && !gh[c.Value] {
			root.Content = filter(root.Content, func(k string, _ *yaml.Node) bool { return k != "alerts" })
		}
	}
}

// filter is a mapping's key and value nodes, less the pairs keep refuses.
func filter(content []*yaml.Node, keep func(string, *yaml.Node) bool) []*yaml.Node {
	var out []*yaml.Node
	for i := 0; i+1 < len(content); i += 2 {
		if keep(content[i].Value, content[i+1]) {
			out = append(out, content[i], content[i+1])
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
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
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
