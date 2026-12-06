package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// readObjects parses a YAML stream configure wrote.
func readObjects(t *testing.T, file string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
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

// secretsOf are the Secrets a pod spec mounts or reads into its env.
func secretsOf(spec any) []string {
	var out []string
	for _, v := range get(spec, "volumes").([]any) {
		if name, ok := get(v, "secret", "secretName").(string); ok {
			out = append(out, name)
		}
	}
	for _, c := range get(spec, "containers").([]any) {
		for _, e := range get(c, "env").([]any) {
			if name, ok := get(e, "valueFrom", "secretKeyRef", "name").(string); ok {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Each connection's adapter pod mounts its own Secrets and token and nothing
// else; the built-ins mount only their tokens.
func TestAdapterPodSecrets(t *testing.T) {
	e := env(t, map[string]string{"SLACK_DIGEST_WEBHOOK_URL": "https://hooks.slack.com/services/digest-secret", "ADAPTER_MEMORY": "slack=300Mi/600Mi"})
	out, log, err := run(t, e, "../../config/agents")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	want := map[string][]string{
		"github":        {"jingles-adapter-github", "jingles-github", "jingles-github-public", "jingles-github-read"},
		alertsSlackConn: {"jingles-adapter-" + alertsSlackConn, alertsSlackSecret},
		digestConn:      {"jingles-adapter-" + digestConn, digestSecret},
		"jingles":       {"jingles-adapter-jingles"},
		"schedule":      {"jingles-adapter-schedule"},
	}
	if _, err := os.Stat(filepath.Join(out, "adapters", alertsGitHubConn+".yaml")); err == nil {
		t.Errorf("%s rendered, though ALERT_SINK is slack", alertsGitHubConn)
	}
	for conn, secrets := range want {
		objs := readObjects(t, filepath.Join(out, "adapters", conn+".yaml"))
		dep := find(t, objs, "Deployment", adapterPrefix+conn)
		spec := get(dep, "spec", "template", "spec")
		if got := secretsOf(spec); !slices.Equal(got, secrets) {
			t.Errorf("%s mounts Secrets %v, want %v", conn, got, secrets)
		}
		if get(spec, "automountServiceAccountToken") != false || get(spec, "serviceAccountName") != adapterSA {
			t.Errorf("%s: service account %v", conn, get(spec, "serviceAccountName"))
		}
		if get(dep, "spec", "strategy", "rollingUpdate", "maxUnavailable") != 0 {
			t.Errorf("%s: strategy %v", conn, get(dep, "spec", "strategy"))
		}
		c := get(spec, "containers", 0)
		if get(c, "readinessProbe", "httpGet", "path") != "/readyz" || get(c, "readinessProbe", "httpGet", "port") != "health" ||
			get(c, "ports", 1, "containerPort") != adapterHealth || get(c, "ports", 0, "containerPort") != adapterPort {
			t.Errorf("%s: probes and ports %v %v", conn, get(c, "readinessProbe"), get(c, "ports"))
		}
		envs := map[string]any{}
		for _, e := range get(c, "env").([]any) {
			envs[get(e, "name").(string)] = get(e, "value")
		}
		if envs["JINGLES_ADAPTER_CONNECTION"] != conn || envs["JINGLES_HOST_URL"] != hostURL ||
			envs["JINGLES_ADAPTER_TOKEN_FILE"] != "/var/run/jingles/adapters/"+conn+"/token" ||
			envs["JINGLES_RUNTIME_TOOLS_RETAIN"] != "2h0m0s" { // agent_timeout's default 1h, plus an hour
			t.Errorf("%s: env %v", conn, envs)
		}
		var paths []string
		for _, m := range get(c, "volumeMounts").([]any) {
			paths = append(paths, get(m, "mountPath").(string))
			if p := get(m, "mountPath").(string); strings.HasPrefix(p, secretsDir) && !strings.HasPrefix(p, secretsDir+"/"+conn+"/") {
				t.Errorf("%s mounts %s", conn, p)
			}
			if get(m, "name") == "data" && get(m, "subPath") == nil {
				t.Errorf("%s mounts the whole PVC", conn)
			}
		}
		if !slices.Contains(paths, "/data/adapters/"+conn) || slices.Contains(paths, "/data/runs") != (conn == "github") {
			t.Errorf("%s mounts %v", conn, paths)
		}
		mem := get(c, "resources", "limits", "memory")
		if want := map[string]string{"github": "1Gi", alertsSlackConn: "600Mi", digestConn: "600Mi"}[conn]; want != "" && mem != want ||
			want == "" && mem != "512Mi" {
			t.Errorf("%s: memory limit %v", conn, mem)
		}
		svc := find(t, objs, "Service", adapterPrefix+conn)
		if get(svc, "spec", "ports", 0, "port") != adapterPort || get(svc, "spec", "selector", connLabel) != conn {
			t.Errorf("%s: Service %v", conn, get(svc, "spec"))
		}
	}
	// One source ConfigMap per adapter, named in each of its pods.
	b, err := os.ReadFile(filepath.Join(out, "adapters", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var k kustomization
	if err := yaml.Unmarshal(b, &k); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, g := range k.ConfigMapGenerator {
		names = append(names, g.Name)
		if !g.Options.Immutable || !g.Options.DisableNameSuffixHash {
			t.Errorf("%s: %+v", g.Name, g.Options)
		}
	}
	if len(names) != 4 {
		t.Errorf("source ConfigMaps %v, want one per adapter", names)
	}
	source := get(find(t, readObjects(t, filepath.Join(out, "adapters", digestConn+".yaml")), "Deployment", ""), "spec", "template", "spec", "volumes", 0, "configMap", "name")
	if source != get(find(t, readObjects(t, filepath.Join(out, "adapters", alertsSlackConn+".yaml")), "Deployment", ""), "spec", "template", "spec", "volumes", 0, "configMap", "name") ||
		!slices.Contains(names, source.(string)) || !strings.HasPrefix(source.(string), "jingles-adapter-slack-") {
		t.Errorf("slack's connections run %v, not one of %v", source, names)
	}
	if strings.Contains(log, "digest-secret") {
		t.Error("the log shows a secret")
	}

	// The adapters overlay applies alone, as the main one renders it.
	alone := kustomize(t, filepath.Join(out, "adapters"))
	all := kustomize(t, out)
	for _, o := range alone {
		name := get(o, "metadata", "name").(string)
		if got := find(t, all, o["kind"].(string), name); !equalYAML(t, got, o) {
			t.Errorf("%s %s differs alone from within the main overlay", o["kind"], name)
		}
		if get(o, "metadata", "namespace") != "jingles-test" {
			t.Errorf("%s %s is not in the namespace", o["kind"], name)
		}
	}
	if len(alone) != 2*len(want)+4 { // a Deployment and Service per connection; one ConfigMap per adapter
		t.Errorf("adapters overlay has %d objects", len(alone))
	}
}

func equalYAML(t *testing.T, a, b any) bool {
	t.Helper()
	x, err1 := yaml.Marshal(a)
	y, err2 := yaml.Marshal(b)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	return bytes.Equal(x, y)
}

// Tokens come from the key beside jingles.env: the same on every render, one
// per connection, and a new key makes new ones.
func TestAdapterTokensAreStable(t *testing.T) {
	dir := t.TempDir()
	token := func(conn string) string {
		t.Helper()
		out, log, err := runIn(t, dir, env(t, nil), "testdata/agents")
		if err != nil {
			t.Fatalf("%v\n%s", err, log)
		}
		b, err := os.ReadFile(filepath.Join(out, "secrets", adapterPrefix+conn, "token"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(log, string(b)) {
			t.Error("the log shows a token")
		}
		return string(b)
	}
	first := token("github")
	if fi, err := os.Stat(filepath.Join(dir, "adapter-tokens.key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token key: %v %v", fi, err)
	}
	if again := token("github"); again != first || len(first) != 64 {
		t.Errorf("token changed across renders: %q, then %q", first, again)
	}
	if token("schedule") == first {
		t.Error("two connections share a token")
	}
	if err := os.Remove(filepath.Join(dir, "adapter-tokens.key")); err != nil {
		t.Fatal(err)
	}
	if token("github") == first {
		t.Error("a new key kept the token")
	}
	if err := os.WriteFile(filepath.Join(dir, "adapter-tokens.key"), []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runIn(t, dir, env(t, nil), "testdata/agents"); err == nil || !strings.Contains(err.Error(), "adapter-tokens.key") {
		t.Errorf("a bad key: %v", err)
	}
}

// untar is a tarball's files, failing on anything but fixed-owner regular files.
func untar(t *testing.T, b []byte) map[string]string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	out := map[string]string{}
	var order []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg || h.Mode != 0o644 || h.Uid != 0 || h.Gid != 0 || !h.ModTime.IsZero() && h.ModTime.Unix() != 0 {
			t.Errorf("%s: %+v", h.Name, h)
		}
		c, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = string(c)
		order = append(order, h.Name)
	}
	if !slices.IsSorted(order) {
		t.Errorf("entries not sorted: %v", order)
	}
	return out
}

// The GitHub adapter's source is what its build reaches, at the repo's paths,
// and the same bytes every time.
func TestSourceTarball(t *testing.T) {
	tools := toolPackages(testAdapters(t), "github")
	if len(tools) == 0 {
		t.Fatal("the GitHub adapter lists no tools")
	}
	b, err := sourceTarball(repoRoot, "github", tools...)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d bytes of %d", len(b), maxSourceBytes)
	again, err := sourceTarball(repoRoot, "github", tools...)
	if err != nil || !bytes.Equal(b, again) {
		t.Fatalf("not deterministic: %v", err)
	}
	files := untar(t, b)
	for _, f := range []string{"adapters/github/main.go", "adapters/github/go.mod", "adapters/github/go.sum",
		"adapters/github/wire/wire.go", "adapters/github/cmd/jingles-push/main.go", "adapters/github/runpod/push.go", "adapterkit/go.mod", "adapterkit/go.sum", "adapterkit/serve/main.go", "adapterkit/rpc/rpc.go"} {
		if _, ok := files[f]; !ok {
			t.Errorf("no %s", f)
		}
	}
	for f := range files {
		if strings.HasSuffix(f, "_test.go") || strings.Contains(f, "/testdata/") ||
			strings.HasPrefix(f, "adapterkit/conformance/") || strings.HasPrefix(f, "adapterkit/remote/") || strings.HasPrefix(f, "adapterkit/adaptertest/") {
			t.Errorf("%s is in the source", f)
		}
	}
	if t.Failed() {
		t.Log(slices.Sorted(maps.Keys(files)))
	}
}

// fakeRepo is a repo with adapter x, whose main has the given imports and files.
func fakeRepo(t *testing.T, imports string, extra map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	files := map[string]string{
		"adapterkit/go.mod":       "module github.com/jgchn/jingles/adapterkit\n\ngo 1.27\n",
		"adapterkit/serve/s.go":   "package serve\n",
		"adapterkit/unused/u.go":  "package unused\n",
		"adapters/x/go.mod":       "module github.com/jgchn/jingles/adapters/x\n\ngo 1.27\n",
		"adapters/x/main.go":      "package main\n\nimport (\n" + imports + ")\n\nfunc main() {}\n",
		"adapters/x/main_test.go": "package main\n\nimport _ \"github.com/jgchn/jingles/adapterkit/unused\"\n",
		"adapters/x/gen.go":       "//go:build ignore\n\npackage main\n\nimport _ \"github.com/jgchn/jingles/engine/nothere\"\n",
		"engine/go.mod":           "module github.com/jgchn/jingles/engine\n",
		"engine/e/e.go":           "package e\n",
		// The adapter's engine tests, a module of their own, are no part of its source.
		"adapters/x/enginetest/go.mod":    "module github.com/jgchn/jingles/adapters/x/enginetest\n\ngo 1.27\n",
		"adapters/x/enginetest/x_test.go": "package enginetest\n\nimport _ \"github.com/jgchn/jingles/engine/harness\"\n",
	}
	maps.Copy(files, extra)
	for f, c := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, f), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return repo
}

func TestSourceTarballRefuses(t *testing.T) {
	kit := "\t_ \"github.com/jgchn/jingles/adapterkit/serve\"\n"
	b, err := sourceTarball(fakeRepo(t, kit, nil), "x")
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(untar(t, b))); !slices.Equal(got, []string{"adapterkit/go.mod", "adapterkit/serve/s.go", "adapters/x/go.mod", "adapters/x/main.go"}) {
		t.Errorf("files %v", got)
	}

	// A tool's package is walked too.
	tool := map[string]string{"adapters/x/cmd/t/main.go": "package main\n\nimport _ \"github.com/jgchn/jingles/adapterkit/unused\"\n\nfunc main() {}\n"}
	b, err = sourceTarball(fakeRepo(t, kit, tool), "x", "./cmd/t")
	if err != nil {
		t.Fatal(err)
	}
	if got := untar(t, b); got["adapters/x/cmd/t/main.go"] == "" || got["adapterkit/unused/u.go"] == "" {
		t.Errorf("tool files missing: %v", slices.Sorted(maps.Keys(got)))
	}

	if _, err := sourceTarball(fakeRepo(t, kit+"\t_ \"github.com/jgchn/jingles/engine/e\"\n", nil), "x"); err == nil || !strings.Contains(err.Error(), "may import only adapterkit") {
		t.Errorf("an engine import: %v", err)
	}
	// Random text barely compresses: past the limit, rendering fails.
	noise := "package serve\n\nvar noise = `" + string(randomASCII(2*maxSourceBytes)) + "`\n"
	if _, err := sourceTarball(fakeRepo(t, kit, map[string]string{"adapterkit/serve/noise.go": noise}), "x"); err == nil || !strings.Contains(err.Error(), "ConfigMap") {
		t.Errorf("an oversize source: %v", err)
	}
}

// randomASCII is n letters from a fixed generator, which gzip cannot shrink
// below half.
func randomASCII(n int) []byte {
	out := make([]byte, n)
	x := uint64(88172645463325252)
	for i := range out {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		out[i] = byte('a' + x%26)
	}
	return out
}

// An overlay adds env to one connection's adapter by a patch on its container,
// as the kind job points the adapters at their mock connections.
func TestAdapterEnvPatch(t *testing.T) {
	out, log, err := run(t, env(t, nil), "testdata/agents")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	overlay := filepath.Join(t.TempDir(), "kind")
	if err := os.MkdirAll(overlay, 0o755); err != nil {
		t.Fatal(err)
	}
	adapters, err := filepath.Abs(filepath.Join(out, "adapters"))
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(overlay, adapters)
	if err != nil {
		t.Fatal(err)
	}
	k := "resources: [" + filepath.ToSlash(rel) + "]\npatches:\n  - patch: |\n" +
		"      { kind: Deployment, apiVersion: apps/v1, metadata: { name: jingles-adapter-github },\n" +
		"        spec: { template: { spec: { containers: [ { name: adapter, env: [ { name: JINGLES_GITHUB_API_URL, value: \"http://fakegithub\" } ] } ] } } } }\n"
	if err := os.WriteFile(filepath.Join(overlay, "kustomization.yaml"), []byte(k), 0o644); err != nil {
		t.Fatal(err)
	}
	c := get(find(t, kustomize(t, overlay), "Deployment", "jingles-adapter-github"), "spec", "template", "spec", "containers", 0)
	envs := map[string]any{}
	for _, e := range get(c, "env").([]any) {
		envs[get(e, "name").(string)] = get(e, "value")
	}
	if envs["JINGLES_GITHUB_API_URL"] != "http://fakegithub" || envs["JINGLES_ADAPTER_CONNECTION"] != "github" {
		t.Errorf("env %v", envs)
	}
}
