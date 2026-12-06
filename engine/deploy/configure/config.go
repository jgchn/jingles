package main

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/internal/config"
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

// The alerts connection ALERT_SINK makes: a Slack webhook (the role alerts) or
// a GitHub connection whose only token comments on ALERT_ISSUE.
const (
	alertsSlackConn    = "slack-alerts"
	alertsSlackSecret  = "jingles-slack-alerts"
	alertsWebhook      = "alerts"
	alertsGitHubConn   = "github-alerts"
	alertsGitHubSecret = "jingles-github-alerts"
)

// The digest's connection (grants/digest.yaml), whose Secret is
// SLACK_DIGEST_WEBHOOK_URL. Without it the grant and the connection are dropped:
// the controller does not start until every connection's Secret exists.
const (
	digestAgent  = "daily-digest"
	digestConn   = "slack-digest"
	digestSecret = "jingles-slack-digest"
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

// hasGrant reports whether some grants file grants agent.
func (a *assembler) hasGrant(agent string) bool {
	grants := lookup(a.root, "agents")
	for j := 0; grants != nil && j+1 < len(grants.Content); j += 2 {
		if grants.Content[j].Value == agent {
			return true
		}
	}
	return false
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
	buf.WriteString("# Generated by engine/deploy/configure from jingles.env, settings.yaml, and\n" +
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

// buildConfig is config.yaml: settings, then jingles.env's values and a
// connection of each built-in adapter, then every grants file in name order,
// validated as the controller will load it.
func buildConfig(settings []byte, grants map[string][]byte, v *values) ([]byte, *config.Config, error) {
	a := newAssembler()
	if err := a.merge("settings.yaml", settings); err != nil {
		return nil, nil, err
	}
	type setting struct {
		path  string
		value any
	}
	sets := []setting{
		{"owner", v.get("GITHUB_USER")},
		{"namespace", v.namespace},
		{"timezone", v.get("TIMEZONE")},
		{"connections.github.scope", v.repos},
		{"connections.github.settings.posting.default", v.posting},
		{"llm.base_url", v.get("LITELLM_BASE_URL")},
		{"agent_settings.ci_approver.mode", v.ciApproverMode},
		{"agent_settings.issues.backfill", v.issuesBackfill},
		{"images.agent", v.get("IMAGE")},
		{"images.sandbox", v.get("IMAGE")},
	}
	switch v.alertSink {
	case "slack":
		sets = append(sets,
			setting{"connections." + alertsSlackConn, map[string]any{
				"adapter": "slack", "secrets": map[string]string{alertsWebhook: alertsSlackSecret}}},
			setting{"alerts.connection", alertsSlackConn}, setting{"alerts.to", alertsWebhook})
	case "github":
		repo, _, _ := strings.Cut(v.get("ALERT_ISSUE"), "#")
		sets = append(sets,
			setting{"connections." + alertsGitHubConn, map[string]any{
				"adapter": "github", "secrets": map[string]string{"write": alertsGitHubSecret}, "scope": []string{repo}}},
			setting{"alerts.connection", alertsGitHubConn}, setting{"alerts.to", v.get("ALERT_ISSUE")})
	}
	for _, s := range sets {
		if err := a.set(s.path, s.value); err != nil {
			return nil, nil, err
		}
	}
	// Every built-in adapter is connected under its own name, unless
	// settings.yaml connects it itself.
	for _, info := range adapters {
		if conns := lookup(a.root, "connections"); info.Builtin && (conns == nil || lookup(conns, info.Name) == nil) {
			if err := a.set("connections."+info.Name, map[string]any{"adapter": info.Name}); err != nil {
				return nil, nil, err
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
			return nil, nil, err
		}
	}
	drop := v.disabled
	if !v.slackDigest && a.hasGrant(digestAgent) {
		if !slices.Contains(drop, digestAgent) {
			drop = append(slices.Clone(drop), digestAgent)
		}
		a.dropConnection(digestConn)
	}
	if err := a.drop(drop); err != nil {
		return nil, nil, err
	}
	// The alias applies to every model config names, so it goes in last.
	if alias := v.get("LITELLM_MODEL_ALIAS"); alias != "" {
		cfg, err := parse(a)
		if err != nil {
			return nil, nil, err
		}
		aliases := map[string]string{cfg.Models.Default: alias}
		for _, m := range cfg.Models.Agents {
			aliases[m] = alias
		}
		if err := a.set("llm.litellm_aliases", aliases); err != nil {
			return nil, nil, err
		}
	}
	cfg, err := parse(a)
	if err != nil {
		return nil, nil, err
	}
	if err := checkWiring(cfg); err != nil {
		return nil, nil, err
	}
	b, err := a.bytes()
	return b, cfg, err
}

func parse(a *assembler) (*config.Config, error) {
	b, err := a.bytes()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Parse(b)
	if err != nil {
		return nil, fmt.Errorf("config.yaml does not validate:\n%w", err)
	}
	return cfg, nil
}

// checkWiring fails when config.yaml names something base/ and the adapter
// pods do not have.
func checkWiring(cfg *config.Config) error {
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
