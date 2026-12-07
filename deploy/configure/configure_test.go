package main

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/check"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

// env is jingles.env.example with every REPLACE_ME filled in and the overrides.
func env(t *testing.T, overrides map[string]string) string {
	t.Helper()
	b, err := os.ReadFile("../jingles.env.example")
	if err != nil {
		t.Fatal(err)
	}
	fill := map[string]string{
		"NAMESPACE": "jingles-test", "IMAGE": "ghcr.io/example/jingles:" + sha, "STORAGE_CLASS": "rwx",
		"GITHUB_USER": "octo", "REPOS": "example/one,example/two", "GITHUB_TOKEN": "write-secret",
		"GITHUB_READ_TOKEN": "read-secret", "LITELLM_KEY": "llm-secret", "RUNTIME_IMAGE": "ghcr.io/example/runtime:" + sha,
		"LITELLM_BASE_URL": "https://litellm.example.internal", "LITELLM_IP": "10.1.2.3",
		"DEPS_EGRESS_CIDRS": "142.250.0.0/15, 104.16.0.0/13",
		"SLACK_WEBHOOK_URL": "https://hooks.slack.com/triggers/secret",
	}
	for k, v := range overrides {
		fill[k] = v
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		k, _, ok := strings.Cut(line, "=")
		if v, set := fill[k]; ok && set && !strings.HasPrefix(line, "#") {
			line = k + "=" + v
			delete(fill, k)
		}
		out = append(out, line)
	}
	for k, v := range fill { // keys the example leaves out
		out = append(out, k+"="+v)
	}
	return strings.Join(out, "\n")
}

// run renders with the fixture agents into a temp dir and returns it.
func run(t *testing.T, envText, agents string) (string, string, error) {
	t.Helper()
	return runIn(t, t.TempDir(), envText, agents)
}

// runIn renders into dir/generated, with jingles.env and the token key in dir.
func runIn(t *testing.T, dir, envText, agents string) (string, string, error) {
	t.Helper()
	envFile := filepath.Join(dir, "jingles.env")
	if err := os.WriteFile(envFile, []byte(envText), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "generated")
	var log bytes.Buffer
	err := configure(options{env: envFile, deploy: "../../engine/deploy", settings: "../settings.yaml", agents: agents, out: out, repo: repoRoot, built: testAdapters(t)}, &log)
	return out, log.String(), err
}

func TestRender(t *testing.T) {
	out, log, err := run(t, env(t, map[string]string{"DISABLE_AGENTS": "pr-assigner", "ISSUES_BACKFILL": "false"}), "testdata/agents")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log, "pr-assigner has no grant") {
		t.Errorf("log does not note the disabled agent:\n%s", log)
	}
	for _, secret := range []string{"write-secret", "read-secret", "llm-secret", "hooks.slack.com"} {
		if strings.Contains(log, secret) {
			t.Errorf("the log shows a secret: %s", log)
		}
	}
	b, err := os.ReadFile(filepath.Join(out, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := check.ParseConfig(b)
	if err != nil {
		t.Fatalf("config.yaml: %v", err)
	}
	cfg, err = checkConfig(t, cfg)
	if err != nil {
		t.Fatalf("config.yaml: %v", err)
	}
	if cfg.Owner != "octo" || cfg.Namespace != "jingles-test" || len(cfg.Scope("github")) != 2 ||
		cfg.Settings("github")["posting"].(map[string]any)["default"] != "auto" || cfg.Alerts.Connection != alertsSlackConn || cfg.Alerts.To != alertsWebhook ||
		cfg.Images["agent"] != "ghcr.io/example/jingles:"+sha || cfg.Images["sandbox"] != cfg.Images["agent"] {
		t.Errorf("config = %+v", cfg)
	}
	if v, _ := cfg.Lookup("github", "issues.backfill"); v != false {
		t.Error("ISSUES_BACKFILL=false left backfill on")
	}
	if _, ok := cfg.Actions("github")["pr.review.request"]; cfg.Grant("pr-fixer", "github") == nil || cfg.Grant("pr-assigner", "github") != nil || !ok {
		t.Errorf("grants: %v, actions: %v", cfg.Agents, cfg.Actions("github"))
	}
	for _, f := range []string{"agents/assigner.py", "agents/pr-fixer.md", "agents/CLAUDE.md"} {
		if _, err := os.Stat(filepath.Join(out, f)); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "agents", "grants")); err == nil {
		t.Error("grants/ went into the agents ConfigMap")
	}
	fi, err := os.Stat(filepath.Join(out, "secrets", "jingles-github", "GITHUB_TOKEN"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("secret file: %v %v", fi, err)
	}
}

// ALERT_SINK=github makes the github-alerts connection, with the alerts token
// as its only Secret.
func TestRenderGitHubAlerts(t *testing.T) {
	out, log, err := run(t, env(t, map[string]string{"ALERT_SINK": "github", "ALERT_ISSUE": "jgchn/jingles#7",
		"GITHUB_ALERTS_TOKEN": "alerts-token"}), "testdata/agents")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	b, err := os.ReadFile(filepath.Join(out, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := check.ParseConfig(b)
	if err != nil {
		t.Fatal(err)
	}
	cn := cfg.Connections[alertsGitHubConn]
	if cfg.Alerts.Connection != alertsGitHubConn || cfg.Alerts.To != "jgchn/jingles#7" || cn == nil ||
		cn.Secrets["write"] != alertsGitHubSecret || len(cn.Secrets) != 1 || cfg.Connections[alertsSlackConn] != nil {
		t.Errorf("alerts = %+v, connection %+v", cfg.Alerts, cn)
	}
}

// Each name in GITHUB_CONNECTIONS is a connection github-<name> like github,
// with its own repos, tokens, pod, and (with AGENTS) agents.
func TestRenderGitHubConnections(t *testing.T) {
	out, log, err := run(t, env(t, map[string]string{"GITHUB_CONNECTIONS": "jgchn, my-org",
		"GITHUB_JGCHN_REPOS": "jgchn/jingles", "GITHUB_JGCHN_TOKEN": "jgchn-secret", "GITHUB_JGCHN_READ_TOKEN": "jgchn-read-secret",
		"GITHUB_JGCHN_AGENTS": "pr-reviewer", "GITHUB_MY_ORG_REPOS": "my-org/a,my-org/b",
		"GITHUB_MY_ORG_TOKEN": "org-secret", "GITHUB_MY_ORG_READ_TOKEN": "org-read-secret"}), "../../config/agents")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if strings.Contains(log, "secret") {
		t.Errorf("the log shows a secret: %s", log)
	}
	b, err := os.ReadFile(filepath.Join(out, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := check.ParseConfig(b)
	if err != nil {
		t.Fatalf("config.yaml: %v", err)
	}
	if cfg, err = checkConfig(t, cfg); err != nil {
		t.Fatalf("config.yaml: %v", err)
	}
	jg, org := cfg.Connections["github-jgchn"], cfg.Connections["github-my-org"]
	if jg == nil || org == nil {
		t.Fatalf("connections: %v", slices.Sorted(maps.Keys(cfg.Connections)))
	}
	if jg.Like != "github" || jg.Adapter != "github" || !slices.Equal(jg.Scope, []string{"jgchn/jingles"}) ||
		jg.Secrets["write"] != "jingles-github-jgchn" || jg.Secrets["read"] != "jingles-github-jgchn-read" || len(jg.Secrets) != 2 {
		t.Errorf("github-jgchn = %+v", jg)
	}
	if !slices.Equal(org.Scope, []string{"my-org/a", "my-org/b"}) || len(org.Agents) != 0 {
		t.Errorf("github-my-org = %+v", org)
	}
	if cfg.Grant("pr-reviewer", "github-jgchn") == nil || cfg.Grant("pr-fixer", "github-jgchn") != nil ||
		cfg.Grant("pr-fixer", "github-my-org") == nil {
		t.Errorf("grants: %v", cfg.Agents)
	}
	if got := cfg.SourceConnections("pr-reviewer", "github"); !slices.Equal(got, []string{"github", "github-jgchn", "github-my-org"}) {
		t.Errorf("pr-reviewer watches %v", got)
	}
	for conn, secrets := range map[string][]string{
		"github-jgchn":  {"jingles-adapter-github-jgchn", "jingles-github-jgchn", "jingles-github-jgchn-read"},
		"github-my-org": {"jingles-adapter-github-my-org", "jingles-github-my-org", "jingles-github-my-org-read"},
	} {
		dep := find(t, readObjects(t, filepath.Join(out, "adapters", conn+".yaml")), "Deployment", adapterPrefix+conn)
		if got := secretsOf(get(dep, "spec", "template", "spec")); !slices.Equal(got, secrets) {
			t.Errorf("%s mounts Secrets %v, want %v", conn, got, secrets)
		}
	}
	for file, want := range map[string]string{"jingles-github-jgchn/GITHUB_JGCHN_TOKEN": "jgchn-secret",
		"jingles-github-my-org-read/GITHUB_MY_ORG_READ_TOKEN": "org-read-secret"} {
		if b, err := os.ReadFile(filepath.Join(out, "secrets", file)); err != nil || string(b) != want {
			t.Errorf("secret %s: %v", file, err)
		}
	}
	kustomize(t, out)
}

// An agent DISABLE_AGENTS names stays off a connection whose AGENTS lists it.
func TestRenderGitHubConnectionDisabledAgent(t *testing.T) {
	out, log, err := run(t, env(t, map[string]string{"GITHUB_CONNECTIONS": "jgchn", "GITHUB_JGCHN_REPOS": "jgchn/jingles",
		"GITHUB_JGCHN_TOKEN": "t-secret", "GITHUB_JGCHN_READ_TOKEN": "r-secret",
		"GITHUB_JGCHN_AGENTS": "pr-reviewer,pr-fixer", "DISABLE_AGENTS": "pr-fixer"}), "../../config/agents")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	b, err := os.ReadFile(filepath.Join(out, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := check.ParseConfig(b)
	if err != nil {
		t.Fatalf("config.yaml: %v", err)
	}
	if cfg.Grant("pr-reviewer", "github-jgchn") == nil || cfg.Grant("pr-fixer", "github-jgchn") != nil {
		t.Errorf("grants: %v", cfg.Agents)
	}
}

func TestRenderRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		env, want string
	}{
		"placeholder":      {env(t, map[string]string{"LITELLM_KEY": "REPLACE_ME"}), "LITELLM_KEY"},
		"moving tag":       {env(t, map[string]string{"IMAGE": "ghcr.io/example/jingles:main"}), "not a commit sha"},
		"python switch":    {env(t, nil) + "\nFIXER=on\n", "DISABLE_AGENTS"},
		"unknown key":      {env(t, nil) + "\nTYPO=1\n", `unknown key "TYPO"`},
		"unknown agent":    {env(t, map[string]string{"DISABLE_AGENTS": "pr-nobody"}), "no grant for pr-nobody"},
		"bad webhook":      {env(t, map[string]string{"SLACK_WEBHOOK_URL": "https://evil.example"}), "hooks.slack.com"},
		"github sink":      {env(t, map[string]string{"ALERT_SINK": "github"}), "ALERT_ISSUE and GITHUB_ALERTS_TOKEN"},
		"bad repo":         {env(t, map[string]string{"REPOS": "nope"}), "want a repo, owner/name"},
		"bad deps cidr":    {env(t, map[string]string{"DEPS_EGRESS_CIDRS": "1.2.3.4"}), "not a CIDR"},
		"moving runtime":   {env(t, map[string]string{"RUNTIME_IMAGE": "ghcr.io/example/runtime:latest"}), "RUNTIME_IMAGE tag"},
		"bad memory":       {env(t, map[string]string{"ADAPTER_MEMORY": "github=1G"}), "ADAPTER_MEMORY"},
		"bad adapter cidr": {env(t, map[string]string{"ADAPTER_EGRESS_CIDRS": "10.0.0.1"}), "ADAPTER_EGRESS_CIDRS"},
		"grant in env key": {env(t, map[string]string{"POSTING": "sometimes"}), "POSTING must be one of"},
		"connection keys":  {env(t, map[string]string{"GITHUB_CONNECTIONS": "jgchn", "GITHUB_JGCHN_REPOS": "jgchn/jingles"}), "GITHUB_JGCHN_TOKEN"},
		"connection name":  {env(t, map[string]string{"GITHUB_CONNECTIONS": "JG_chn"}), "not lowercase words"},
		"connection clash": {env(t, map[string]string{"GITHUB_CONNECTIONS": "read"}), "clash"},
		"unlisted keys":    {env(t, nil) + "\nGITHUB_JGCHN_TOKEN=x\n", `unknown key "GITHUB_JGCHN_TOKEN"`},
		"connection agent": {env(t, map[string]string{"GITHUB_CONNECTIONS": "jgchn", "GITHUB_JGCHN_REPOS": "jgchn/jingles",
			"GITHUB_JGCHN_TOKEN": "t-secret", "GITHUB_JGCHN_READ_TOKEN": "r-secret", "GITHUB_JGCHN_AGENTS": "pr-nobody"}), "no grant for pr-nobody on github"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := run(t, c.env, "testdata/agents")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("the error shows a secret: %v", err)
			}
		})
	}
	if _, _, err := run(t, env(t, map[string]string{"LITELLM_KEY": "REPLACE_ME"}), "testdata/agents"); err != nil &&
		strings.Contains(err.Error(), "llm-secret") {
		t.Error("an error shows a secret")
	}
}

// Every grants file is merged, and a key two of them set fails loudly.
func TestDuplicateGrantKeys(t *testing.T) {
	v, err := checkEnv(mustParseEnv(t, env(t, nil)), testAdapters(t))
	if err != nil {
		t.Fatal(err)
	}
	settings, err := os.ReadFile("../settings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	a := "connections:\n  github:\n    actions:\n      pr.read:\n        rest: [{ method: GET, path: \"/repos/{repo}/pulls/{number}\" }]\n"
	g := "agents:\n  pr-fixer:\n    github: { read: [pr.read] }\n"
	for name, c := range map[string]struct {
		grants map[string][]byte
		want   string
	}{
		"action twice":     {map[string][]byte{"a.yaml": []byte(a), "b.yaml": []byte(a)}, "connections.github.actions.pr.read is set in both grants/a.yaml and grants/b.yaml"},
		"grant twice":      {map[string][]byte{"a.yaml": []byte(g), "b.yaml": []byte(g)}, "agents.pr-fixer.github is set in both grants/a.yaml and grants/b.yaml"},
		"setting":          {map[string][]byte{"a.yaml": []byte("agent_settings:\n  fixer:\n    handle_ci_failures: false\n")}, "agent_settings.fixer.handle_ci_failures is set in both settings.yaml and grants/a.yaml"},
		"env value":        {map[string][]byte{"a.yaml": []byte("owner: someone\n")}, "owner is set in both jingles.env and grants/a.yaml"},
		"image from grant": {map[string][]byte{"a.yaml": []byte("images:\n  agent: x\n")}, "images.agent is set in both jingles.env"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := buildConfig(settings, c.grants, v)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func mustParseEnv(t *testing.T, text string) map[string]string {
	t.Helper()
	m, _, err := parseEnv(text, testAdapters(t))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// kustomize renders dir client-side with kubectl, or skips.
func kustomize(t *testing.T, dir string) []map[string]any {
	t.Helper()
	tool := "kubectl"
	if _, err := exec.LookPath(tool); err != nil {
		t.Skip("kubectl is not installed, so the overlays are not rendered")
	}
	cmd := exec.Command(tool, "kustomize", dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s kustomize %s: %v\n%s", tool, dir, err, stderr.String())
	}
	var objs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var o map[string]any
		if err := dec.Decode(&o); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o)
	}
	return objs
}

func find(t *testing.T, objs []map[string]any, kind, namePrefix string) map[string]any {
	t.Helper()
	for _, o := range objs {
		name, _ := get(o, "metadata", "name").(string)
		if o["kind"] == kind && strings.HasPrefix(name, namePrefix) {
			return o
		}
	}
	t.Fatalf("no %s %s*", kind, namePrefix)
	return nil
}

// get walks maps by key and lists by int index.
func get(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

func ports(rule any) []int {
	var out []int
	for _, p := range get(rule, "ports").([]any) {
		out = append(out, get(p, "port").(int))
	}
	return out
}

func TestKustomize(t *testing.T) {
	out, _, err := run(t, env(t, nil), "testdata/agents")
	if err != nil {
		t.Fatal(err)
	}
	objs := kustomize(t, out)
	for _, o := range objs {
		if get(o, "metadata", "namespace") != "jingles-test" {
			t.Errorf("%s %s is not in the namespace", o["kind"], get(o, "metadata", "name"))
		}
	}

	role := find(t, objs, "Role", "jingles-controller")
	want := map[string][]string{
		"jobs": {"create", "get", "list", "watch", "delete"}, "pods": {"get", "list", "watch"},
		"pods/log": {"get", "list", "watch"}, "configmaps": {"get", "list", "watch", "delete"},
		"secrets": {"create", "update", "delete", "list"},
	}
	got := map[string][]string{}
	for _, r := range get(role, "rules").([]any) {
		for _, res := range get(r, "resources").([]any) {
			for _, verb := range get(r, "verbs").([]any) {
				got[res.(string)] = append(got[res.(string)], verb.(string))
			}
		}
	}
	for res, verbs := range want {
		if !slices.Equal(got[res], verbs) {
			t.Errorf("Role %s: %v, want %v", res, got[res], verbs)
		}
	}
	if len(got) != len(want) {
		t.Errorf("Role covers %v, want only %v", got, want)
	}
	if get(find(t, objs, "RoleBinding", "jingles-controller"), "subjects", 0, "namespace") != "jingles-test" {
		t.Error("the RoleBinding's subject is not in the namespace")
	}

	svc := find(t, objs, "Service", "jingles-controller-internal")
	if p := get(svc, "spec", "ports", 1); get(p, "name") != "api-proxy" || get(p, "port") != 8082 {
		t.Errorf("Service ports: %v", get(svc, "spec", "ports"))
	}
	if len(get(svc, "spec", "ports").([]any)) != 2 || get(svc, "spec", "publishNotReadyAddresses") != nil {
		t.Errorf("jingles-controller-internal must serve only 8081 and 8082, and only once the controller is Ready: %v", get(svc, "spec"))
	}
	// Adapters call the host API during the controller's startup reconcile,
	// before its pod is Ready.
	hostSvc := find(t, objs, "Service", "jingles-controller-host")
	if get(hostSvc, "spec", "publishNotReadyAddresses") != true {
		t.Errorf("jingles-controller-host must publish the controller before it is Ready: %v", get(hostSvc, "spec"))
	}
	if p := get(hostSvc, "spec", "ports"); len(p.([]any)) != 1 || get(p, 0, "name") != "host-api" || get(p, 0, "port") != 8083 {
		t.Errorf("jingles-controller-host ports: %v", p)
	}
	if u, _ := url.Parse(hostURL); u == nil || u.Hostname() != get(hostSvc, "metadata", "name") || u.Port() != "8083" {
		t.Errorf("adapters' JINGLES_HOST_URL %s is not jingles-controller-host's 8083", hostURL)
	}

	agent := find(t, objs, "NetworkPolicy", "jingles-agent-egress")
	egress := get(agent, "spec", "egress").([]any)
	if len(egress) != 3 {
		t.Fatalf("agent egress has %d rules, want DNS, the controller, and LiteLLM", len(egress))
	}
	if !slices.Equal(ports(egress[1]), []int{8081, 8082}) || get(egress[1], "to", 0, "podSelector", "matchLabels", "jingles.io/role") != "controller" {
		t.Errorf("agent egress to the controller: %v", egress[1])
	}
	if get(egress[2], "to", 0, "ipBlock", "cidr") != "10.1.2.3/32" || !slices.Equal(ports(egress[2]), []int{443}) || len(get(egress[2], "to").([]any)) != 1 {
		t.Errorf("agent egress: the only ipBlock must be LiteLLM's: %v", egress[2])
	}
	ingress := find(t, objs, "NetworkPolicy", "jingles-controller-ingress")
	if r := get(ingress, "spec", "ingress", 0); !slices.Equal(ports(r), []int{8081, 8082}) ||
		get(r, "from", 0, "podSelector", "matchLabels", "jingles.io/role") != "agent" {
		t.Errorf("controller ingress: %v", r)
	}
	if r := get(ingress, "spec", "ingress", 1); !slices.Equal(ports(r), []int{8083}) ||
		get(r, "from", 0, "podSelector", "matchLabels", "jingles.io/role") != "adapter" || len(get(ingress, "spec", "ingress").([]any)) != 2 {
		t.Errorf("controller ingress: %v", get(ingress, "spec", "ingress"))
	}
	adp := find(t, objs, "NetworkPolicy", "jingles-adapter")
	if r := get(adp, "spec", "ingress"); len(r.([]any)) != 1 || !slices.Equal(ports(get(r, 0)), []int{8090}) ||
		get(r, 0, "from", 0, "podSelector", "matchLabels", "jingles.io/role") != "controller" {
		t.Errorf("adapter ingress: %v", r)
	}
	if e := get(adp, "spec", "egress").([]any); len(e) != 3 || !slices.Equal(ports(e[1]), []int{8083}) ||
		get(e[1], "to", 0, "podSelector", "matchLabels", "jingles.io/role") != "controller" ||
		!slices.Equal(ports(e[2]), []int{443}) || len(get(e[2], "to").([]any)) != 4 {
		t.Errorf("adapter egress: DNS, the host API, and HTTPS to the deps CIDRs and any address: %v", e)
	}
	deps := find(t, objs, "NetworkPolicy", "jingles-deps-egress")
	if get(deps, "spec", "egress", 1, "to", 1, "ipBlock", "cidr") != "104.16.0.0/13" {
		t.Errorf("deps egress: %v", get(deps, "spec", "egress"))
	}
	for _, p := range []map[string]any{agent, deps, adp} {
		if ns := get(p, "spec", "egress", 0, "to", 0, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); ns != "kube-system" {
			t.Errorf("%s DNS namespace = %v, want kube-system", get(p, "metadata", "name"), ns)
		}
	}

	cfgMap := find(t, objs, "ConfigMap", "jingles-config")
	if get(cfgMap, "metadata", "name") != "jingles-config" || get(cfgMap, "immutable") != nil || get(cfgMap, "data", "config.yaml") == nil {
		t.Errorf("jingles-config must be mutable, unhashed, and hold config.yaml: %v", get(cfgMap, "metadata"))
	}
	agents := find(t, objs, "ConfigMap", "jingles-agents-")
	if get(agents, "immutable") != true || get(agents, "metadata", "labels", "jingles.io/agents") != "true" ||
		get(agents, "metadata", "annotations", "jingles.io/source-commit") == nil ||
		get(agents, "data", "assigner.py") == nil || get(agents, "data", "pr-fixer.md") == nil {
		t.Errorf("agents ConfigMap: %v", get(agents, "metadata"))
	}

	dep := find(t, objs, "Deployment", "jingles-controller")
	c := get(dep, "spec", "template", "spec", "containers", 0)
	if get(c, "image") != "ghcr.io/example/jingles:"+sha {
		t.Errorf("image = %v", get(c, "image"))
	}
	var mounts []string
	for _, m := range get(c, "volumeMounts").([]any) {
		if get(m, "mountPath") == "/etc/jingles" && get(m, "subPath") != nil {
			t.Error("jingles-config is mounted with a subPath, so it never reloads")
		}
		mounts = append(mounts, get(m, "mountPath").(string))
	}
	// No connection's Secret: each is its adapter pod's. Every connection's token.
	for _, v := range get(dep, "spec", "template", "spec", "volumes").([]any) {
		if name, _ := get(v, "secret", "secretName").(string); name != "" && !strings.HasPrefix(name, adapterPrefix) {
			t.Errorf("the controller mounts Secret %s", name)
		}
	}
	for _, conn := range []string{"github", alertsSlackConn, "jingles", "schedule"} {
		if !slices.Contains(mounts, check.AdapterTokensDir+"/"+conn) {
			t.Errorf("the controller does not mount %s's adapter token: %v", conn, mounts)
		}
		find(t, objs, "Secret", adapterPrefix+conn)
		find(t, objs, "Deployment", adapterPrefix+conn)
	}
	var envNames []string
	for _, e := range get(c, "env").([]any) {
		envNames = append(envNames, get(e, "name").(string))
	}
	if !slices.Equal(envNames, []string{"JINGLES_CONFIG", "LITELLM_KEY"}) {
		t.Errorf("controller env: %v", envNames)
	}
	if get(find(t, objs, "PersistentVolumeClaim", "jingles-engine-data"), "spec", "storageClassName") != "rwx" {
		t.Error("the PVC has no StorageClass")
	}
	for _, s := range []string{"jingles-github", "jingles-github-read", "jingles-litellm", alertsSlackSecret} {
		find(t, objs, "Secret", s)
	}

	verify := find(t, kustomize(t, filepath.Join(out, "verify")), "Job", "jingles-verify-agent")
	if get(verify, "spec", "template", "spec", "containers", 0, "env", 0, "value") != "https://litellm.example.internal" {
		t.Errorf("verify env: %v", get(verify, "spec", "template", "spec", "containers", 0, "env"))
	}
}

// The repo's own agent files and grants render, once their grants have landed.
func TestRenderRepoAgents(t *testing.T) {
	agents := "../../config/agents"
	if _, err := os.Stat(filepath.Join(agents, "grants", "core.yaml")); err != nil {
		t.Skip("config/agents/grants/core.yaml, with the shared actions, has not landed")
	}
	out, log, err := run(t, env(t, nil), agents)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	kustomize(t, out)
}

// tests/test_deploy_configure.py's per-value cases the table above does not have:
// a digest image, CI_APPROVER_MODE, the storage class, and DNS_NAMESPACE.
func TestRenderValues(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	out, log, err := run(t, env(t, map[string]string{"IMAGE": "registry.test:5000/team/jingles@" + digest, "CI_APPROVER_MODE": "suggest",
		"DNS_NAMESPACE": "dns-system"}), "testdata/agents")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	k, err := os.ReadFile(filepath.Join(out, "kustomization.yaml"))
	if err != nil || !strings.Contains(string(k), "digest: "+digest) || !strings.Contains(string(k), "newName: registry.test:5000/team/jingles") {
		t.Errorf("kustomization.yaml: %v\n%s", err, k)
	}
	b, err := os.ReadFile(filepath.Join(out, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := check.ParseConfig(b)
	if err != nil {
		t.Fatal(err)
	}
	if mode, _ := cfg.Lookup("github", "ci_approver.mode"); mode != "suggest" || cfg.Images["agent"] != "registry.test:5000/team/jingles@"+digest {
		t.Errorf("config: ci_approver.mode %v, images %v", mode, cfg.Images)
	}
	// A Python key that means nothing here is ignored with a note.
	if _, log, err := run(t, env(t, map[string]string{"STATUS_PAGE_HOST": "x.apps.test"}), "testdata/agents"); err != nil ||
		!strings.Contains(log, "STATUS_PAGE_HOST") {
		t.Errorf("an old key: %v\n%s", err, log)
	}
	for name, e := range map[string]string{
		"no storage class":  env(t, map[string]string{"STORAGE_CLASS": "REPLACE_ME_RWX_STORAGE_CLASS"}),
		"bad approver mode": env(t, map[string]string{"CI_APPROVER_MODE": "sometimes"}),
		"bad DNS namespace": env(t, map[string]string{"DNS_NAMESPACE": "Kube_System"}),
	} {
		if _, _, err := run(t, e, "testdata/agents"); err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
	// Last, since it skips without kubectl.
	objs := kustomize(t, out)
	for _, name := range []string{"jingles-agent-egress", "jingles-deps-egress", "jingles-adapter"} {
		p := find(t, objs, "NetworkPolicy", name)
		if ns := get(p, "spec", "egress", 0, "to", 0, "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name"); ns != "dns-system" {
			t.Errorf("%s DNS namespace = %v, want dns-system", name, ns)
		}
	}
}

// daily-digest is on only with SLACK_DIGEST_WEBHOOK_URL: configure adds its
// connection and Secret, and without them drops its grant.
func TestDigestConnection(t *testing.T) {
	agents := "../../config/agents"
	for _, url := range []string{"", "https://hooks.slack.com/services/digest-secret"} {
		out, log, err := run(t, env(t, map[string]string{"SLACK_DIGEST_WEBHOOK_URL": url}), agents)
		if err != nil {
			t.Fatalf("%q: %v\n%s", url, err, log)
		}
		b, err := os.ReadFile(filepath.Join(out, "config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := check.ParseConfig(b)
		if err != nil {
			t.Fatal(err)
		}
		on := url != ""
		if (cfg.Connections["slack-digest"] != nil) != on || (cfg.Grant("daily-digest", "slack-digest") != nil) != on ||
			(cfg.Grant("daily-digest", "jingles") != nil) != on {
			t.Errorf("%q: connection %v, grants %v", url, cfg.Connections["slack-digest"], cfg.Agents["daily-digest"])
		}
		if strings.Contains(string(b), "digest-secret") {
			t.Errorf("config.yaml carries the webhook URL")
		}
		if !on && !strings.Contains(log, "SLACK_DIGEST_WEBHOOK_URL") {
			t.Errorf("no hint to turn it on:\n%s", log)
		}
	}
}
