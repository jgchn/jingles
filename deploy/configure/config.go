package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/check"
)

// Names in base/ that config.yaml must agree with.
const (
	pvcName       = "jingles-engine-data"
	configMapName = "jingles-config"
	agentsName    = "jingles-agents"
	agentsLabel   = "jingles.io/agents"
	agentSA       = "jingles-agent"
	// The DNS rules' namespace in base/networkpolicies.yaml, and where it is.
	baseDNSNamespace = "kube-system"
	dnsSelectorPath  = "/spec/egress/0/to/0/namespaceSelector/matchLabels/kubernetes.io~1metadata.name"
)

// source names a file for duplicate key errors.
const envSource = "jingles.env"

// assembler builds config.yaml as one YAML mapping, remembering where each key
// came from, so a key two files set is reported with both.
type assembler struct {
	root *yaml.Node
	from map[string]string
}

func newAssembler() *assembler {
	return &assembler{root: &yaml.Node{Kind: yaml.MappingNode}, from: map[string]string{}}
}

// leafDepth is how deep files' mappings merge before a key is whole: a setting
// (limits.agent_jobs), an agent setting (agent_settings.fixer.handle_ci_failures),
// an agent's grant on one connection (agents.pr-reviewer.github), or one
// connection's action or scope (connections.github.actions.pr.read). Two files
// setting the same whole key is an error.
func leafDepth(top string) int {
	switch top {
	case "connections":
		return 4
	case "agents", "agent_settings":
		return 3
	}
	return 2
}

// merge adds a file's sections, merging mappings both have down to leafDepth.
func (a *assembler) merge(src string, b []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	if len(doc.Content) == 0 {
		return nil // empty file
	}
	m := doc.Content[0]
	if m.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: want a mapping at the top", src)
	}
	stripComments(m)
	return a.mergeInto(a.root, m, "", 1, 0, src)
}

func (a *assembler) mergeInto(dst, m *yaml.Node, prefix string, depth, leaf int, src string) error {
	for i := 0; i < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		path, l := prefix+k.Value, leaf
		if depth == 1 {
			l = leafDepth(k.Value)
		}
		cur := lookup(dst, k.Value)
		if cur == nil {
			dst.Content = append(dst.Content, k, v)
			a.mark(path, v, depth, l, src)
			continue
		}
		if depth >= l || cur.Kind != yaml.MappingNode || v.Kind != yaml.MappingNode {
			return fmt.Errorf("%s is set in both %s and %s", path, a.source(path), src)
		}
		if err := a.mergeInto(cur, v, path+".", depth+1, l, src); err != nil {
			return err
		}
	}
	return nil
}

// mark records src as the source of path and of its keys down to the leaves.
func (a *assembler) mark(path string, v *yaml.Node, depth, leaf int, src string) {
	a.from[path] = src
	if depth < leaf && v.Kind == yaml.MappingNode {
		for j := 0; j < len(v.Content); j += 2 {
			a.mark(path+"."+v.Content[j].Value, v.Content[j+1], depth+1, leaf, src)
		}
	}
}

// source is the file that set path, or the nearest key above it.
func (a *assembler) source(path string) string {
	for p := path; ; {
		if s, ok := a.from[p]; ok {
			return s
		}
		i := strings.LastIndex(p, ".")
		if i < 0 {
			return "?"
		}
		p = p[:i]
	}
}

// set puts a value from jingles.env at a dotted path, creating the mappings above
// it and replacing a settings default there.
func (a *assembler) set(path string, value any) error {
	var n yaml.Node
	if err := n.Encode(value); err != nil {
		return err
	}
	keys := strings.Split(path, ".")
	parent := a.root
	for _, k := range keys[:len(keys)-1] {
		next := lookup(parent, k)
		if next == nil {
			next = &yaml.Node{Kind: yaml.MappingNode}
			parent.Content = append(parent.Content, scalar(k), next)
		}
		parent = next
	}
	key := keys[len(keys)-1]
	if old := lookup(parent, key); old != nil {
		*old = n
	} else {
		parent.Content = append(parent.Content, scalar(key), &n)
	}
	a.from[path] = envSource
	return nil
}

// grantedOn are the agents some grants file grants on connection conn.
func (a *assembler) grantedOn(conn string) []string {
	var out []string
	grants := lookup(a.root, "agents")
	for j := 0; grants != nil && j+1 < len(grants.Content); j += 2 {
		if g := grants.Content[j+1]; g.Kind == yaml.MappingNode && lookup(g, conn) != nil {
			out = append(out, grants.Content[j].Value)
		}
	}
	return out
}

// dropConnection removes connection name, if a file defined it.
func (a *assembler) dropConnection(name string) {
	conns := lookup(a.root, "connections")
	for j := 0; conns != nil && j+1 < len(conns.Content); j += 2 {
		if conns.Content[j].Value == name {
			conns.Content = slices.Delete(conns.Content, j, j+2)
			return
		}
	}
}

// checkLikeAgents fails on a name in a like: connection's agents: that no grants
// file grants on the connection it is like.
func (a *assembler) checkLikeAgents() error {
	conns := lookup(a.root, "connections")
	var errs []error
	for j := 0; conns != nil && j+1 < len(conns.Content); j += 2 {
		cn := conns.Content[j+1]
		like, agents := lookup(cn, "like"), lookup(cn, "agents")
		if like == nil || agents == nil || agents.Kind != yaml.SequenceNode {
			continue
		}
		granted := a.grantedOn(like.Value)
		for _, ag := range agents.Content {
			if !slices.Contains(granted, ag.Value) {
				path := "connections." + conns.Content[j].Value + ".agents"
				errs = append(errs, fmt.Errorf("%s (from %s): no grant for %s on %s in config/agents/grants/",
					path, a.source(path), ag.Value, like.Value))
			}
		}
	}
	return errors.Join(errs...)
}

// drop removes agents' grants, so they stay disabled.
func (a *assembler) drop(agents []string) error {
	grants := lookup(a.root, "agents")
	for _, name := range agents {
		i := -1
		for j := 0; grants != nil && j+1 < len(grants.Content); j += 2 {
			if grants.Content[j].Value == name {
				i = j
				break
			}
		}
		if i < 0 {
			return fmt.Errorf("DISABLE_AGENTS: no grant for %s in config/agents/grants/", name)
		}
		grants.Content = slices.Delete(grants.Content, i, i+2)
	}
	return nil
}

func (a *assembler) bytes() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("# Generated by deploy/configure from jingles.env, settings.yaml, and\n" +
		"# config/agents/grants/; do not edit, re-run it.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(a.root); err != nil {
		return nil, err
	}
	return buf.Bytes(), enc.Close()
}

func lookup(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalar(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: s} }

// stripComments drops comments: they explain the source files, which say what is
// configured, not the generated one.
func stripComments(n *yaml.Node) {
	n.HeadComment, n.LineComment, n.FootComment = "", "", ""
	for _, c := range n.Content {
		stripComments(c)
	}
}

// buildConfig is config.yaml: settings, then jingles.env's values, the deploy
// values each adapter's deploy.yaml sets from it, and a connection of each
// built-in adapter, then every grants file in name order, validated as the
// controller will load it. offFor says, of each agent dropped for a key left
// unset, which keys turn it on.
func buildConfig(settings []byte, grants map[string][]byte, v *values) (_ []byte, _ *check.Config, offFor map[string][]string, _ error) {
	a := newAssembler()
	if err := a.merge("settings.yaml", settings); err != nil {
		return nil, nil, nil, err
	}
	sets := []setting{
		{"namespace", v.namespace},
		{"timezone", v.get("TIMEZONE")},
		{"llm.base_url", v.get("LITELLM_BASE_URL")},
		{"agent_settings.ci_approver.mode", v.ciApproverMode},
		{"agent_settings.issues.backfill", v.issuesBackfill},
		{"images.agent", v.get("IMAGE")},
		{"images.sandbox", v.get("IMAGE")},
	}
	for _, ad := range v.adapters {
		sets = append(sets, ad.settings(ad.decl(v.env).Config, v.env)...)
	}
	if ad := v.sink(); ad != nil {
		sets = append(sets, ad.settings(ad.deploy.Alerts.Config, v.env)...)
	}
	for _, s := range sets {
		if err := a.set(s.path, s.value); err != nil {
			return nil, nil, nil, err
		}
	}
	// Every built-in adapter is connected under its own name, unless
	// settings.yaml connects it itself.
	for _, ad := range v.adapters {
		if conns := lookup(a.root, "connections"); ad.info.Builtin && (conns == nil || lookup(conns, ad.name) == nil) {
			if err := a.set("connections."+ad.name, map[string]any{"adapter": ad.name}); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	names := make([]string, 0, len(grants))
	for n := range grants {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		if err := a.merge("grants/"+n, grants[n]); err != nil {
			return nil, nil, nil, err
		}
	}
	// A connection an adapter's deploy.yaml keeps only while keys are set is
	// dropped without them, with every agent granted on it: the controller does
	// not start until every connection's Secret exists.
	drop := slices.Clone(v.disabled)
	offFor = map[string][]string{}
	for _, ad := range v.adapters {
		for _, conn := range slices.Sorted(maps.Keys(ad.deploy.Connections)) {
			needs := ad.deploy.Connections[conn].Needs
			if !slices.ContainsFunc(needs, func(k string) bool { return v.get(k) == "" }) {
				continue
			}
			for _, agent := range a.grantedOn(conn) {
				if !slices.Contains(drop, agent) {
					drop = append(drop, agent)
				}
				offFor[agent] = needs
			}
			a.dropConnection(conn)
		}
	}
	// Checked before drop, so an agent DISABLE_AGENTS names stays off a like:
	// connection's agents: too, without failing the render there.
	if err := a.checkLikeAgents(); err != nil {
		return nil, nil, nil, err
	}
	if err := a.drop(drop); err != nil {
		return nil, nil, nil, err
	}
	// The alias applies to every model config names, so it goes in last.
	if alias := v.get("LITELLM_MODEL_ALIAS"); alias != "" {
		cfg, err := parse(a)
		if err != nil {
			return nil, nil, nil, err
		}
		aliases := map[string]string{cfg.Models.Default: alias}
		for _, m := range cfg.Models.Agents {
			aliases[m] = alias
		}
		if err := a.set("llm.litellm_aliases", aliases); err != nil {
			return nil, nil, nil, err
		}
	}
	cfg, err := parse(a)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := checkWiring(cfg); err != nil {
		return nil, nil, nil, err
	}
	b, err := a.bytes()
	return b, cfg, offFor, err
}

func parse(a *assembler) (*check.Config, error) {
	b, err := a.bytes()
	if err != nil {
		return nil, err
	}
	cfg, err := check.ParseConfig(b)
	if err != nil {
		return nil, fmt.Errorf("config.yaml does not validate:\n%w", err)
	}
	return cfg, nil
}

// checkWiring fails when config.yaml names something base/ and the adapter
// pods do not have.
func checkWiring(cfg *check.Config) error {
	c := cfg.Cluster
	for _, w := range []struct {
		key       string
		got, want any
	}{
		{"cluster.pvc", c.PVC, pvcName},
		{"cluster.data_dir", c.DataDir, "/data"},
		{"cluster.config_map", c.ConfigMap, configMapName},
		{"cluster.agents_label", c.AgentsLabel, agentsLabel},
		{"cluster.agent_service_account", c.AgentServiceAccount, agentSA},
		{"cluster.controller_internal_url", c.ControllerInternalURL, "http://jingles-controller-internal:8081"},
		{"cluster.health_port", c.HealthPort, 8080},
		{"cluster.sandbox_api_port", c.SandboxAPIPort, 8081},
		{"cluster.api_proxy_port", c.APIProxyPort, 8082},
		{"cluster.host_api_port", c.HostAPIPort, 8083},
		{"cluster.adapter_url", c.AdapterURL, "http://" + adapterPrefix + "{connection}:8090"},
	} {
		if w.got != w.want {
			return fmt.Errorf("%s is %v, but base/ is wired for %v", w.key, w.got, w.want)
		}
	}
	return nil
}
