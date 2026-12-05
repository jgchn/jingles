package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/internal/config"
)

// The kustomization fields configure writes.
type kustomization struct {
	APIVersion         string      `yaml:"apiVersion"`
	Kind               string      `yaml:"kind"`
	Namespace          string      `yaml:"namespace"`
	NameSuffix         string      `yaml:"nameSuffix,omitempty"`
	Labels             []labels    `yaml:"labels,omitempty"`
	Resources          []string    `yaml:"resources"`
	ConfigMapGenerator []generator `yaml:"configMapGenerator,omitempty"`
	SecretGenerator    []generator `yaml:"secretGenerator,omitempty"`
	Images             []image     `yaml:"images"`
	Patches            []patch     `yaml:"patches,omitempty"`
}

type labels struct {
	Pairs            map[string]string `yaml:"pairs"`
	IncludeSelectors bool              `yaml:"includeSelectors"`
}

type generator struct {
	Name    string     `yaml:"name"`
	Files   []string   `yaml:"files"`
	Options genOptions `yaml:"options"`
}

// genOptions are per generator, never kustomization-wide generatorOptions:
// jingles-config stays mutable and unhashed while the agents ConfigMap is neither.
type genOptions struct {
	DisableNameSuffixHash bool              `yaml:"disableNameSuffixHash,omitempty"`
	Immutable             bool              `yaml:"immutable,omitempty"`
	Labels                map[string]string `yaml:"labels,omitempty"`
	Annotations           map[string]string `yaml:"annotations,omitempty"`
}

type image struct {
	Name    string `yaml:"name"`
	NewName string `yaml:"newName"`
	NewTag  string `yaml:"newTag,omitempty"`
	Digest  string `yaml:"digest,omitempty"`
}

type patch struct {
	Target struct {
		Kind string `yaml:"kind"`
		Name string `yaml:"name"`
	} `yaml:"target"`
	Patch string `yaml:"patch"` // a JSON 6902 patch, as JSON
}

type op struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

func jsonPatch(kind, name string, ops ...op) patch {
	b, _ := json.Marshal(ops)
	p := patch{Patch: string(b)}
	p.Target.Kind, p.Target.Name = kind, name
	return p
}

// newKustomization is an overlay of resources in the install's namespace, with
// the image pinned.
func newKustomization(v *values, resources ...string) kustomization {
	return kustomization{
		APIVersion: "kustomize.config.k8s.io/v1beta1", Kind: "Kustomization",
		Namespace: v.namespace, Resources: resources,
		Images: []image{{Name: "jingles", NewName: v.imageName, NewTag: v.imageTag, Digest: v.digest}},
	}
}

// secret is one Secret of the overlay: its keys, each from the env key of the same name.
type secret struct {
	name string
	keys []string
}

func secrets(v *values) []secret {
	out := []secret{
		{"jingles-github", []string{"GITHUB_TOKEN"}},
		{"jingles-github-read", []string{"GITHUB_READ_TOKEN"}},
		{"jingles-litellm", []string{"LITELLM_KEY"}},
	}
	if v.get("GITHUB_PUBLIC_TOKEN") != "" {
		out = append(out, secret{"jingles-github-public", []string{"GITHUB_PUBLIC_TOKEN"}})
	}
	// The alerts connection's one Secret, as alertsConnection names it.
	switch v.alertSink {
	case "slack":
		out = append(out, secret{alertsSlackSecret, []string{"SLACK_WEBHOOK_URL"}})
	case "github":
		out = append(out, secret{alertsGitHubSecret, []string{"GITHUB_ALERTS_TOKEN"}})
	}
	if v.slackDigest {
		out = append(out, secret{digestSecret, []string{"SLACK_DIGEST_WEBHOOK_URL"}})
	}
	return out
}

// partOf labels every object of an overlay, its selectors included. The
// adapters overlay has its own, so it applies alone with the same selectors.
func partOf() []labels {
	return []labels{{Pairs: map[string]string{
		"app.kubernetes.io/name": "jingles", "app.kubernetes.io/part-of": "jingles"}}}
}

// render writes the overlays into out, which it empties first: the main one,
// adapters/ (which the main one includes), and verify/.
func render(out, deployDir, repo string, v *values, cfg *config.Config, configYAML []byte, agents map[string]string, commit string, key []byte) error {
	if err := os.RemoveAll(out); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(out, "verify"), 0o755); err != nil {
		return err
	}
	// Overlays name base/ and verify/ relative to themselves; symlinks
	// are resolved first, as kustomize resolves them.
	real := func(p string) (string, error) {
		p, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(p)
	}
	rel := func(from string, dir string) (string, error) {
		a, err := real(filepath.Join(out, from))
		if err != nil {
			return "", err
		}
		b, err := real(filepath.Join(deployDir, dir))
		if err != nil {
			return "", err
		}
		r, err := filepath.Rel(a, b)
		return filepath.ToSlash(r), err
	}
	base, err1 := rel("", "base")
	verifyDir, err2 := rel("verify", "verify")
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(out, "agents"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "config.yaml"), configYAML, 0o644); err != nil {
		return err
	}
	var agentFiles []string
	for _, name := range slices.Sorted(maps.Keys(agents)) {
		if err := os.WriteFile(filepath.Join(out, "agents", name), []byte(agents[name]), 0o644); err != nil {
			return err
		}
		agentFiles = append(agentFiles, "agents/"+name)
	}

	// Each secret value goes to a 0600 file that a secretGenerator reads, so none is
	// on a command line or printed, and rendering needs no cluster.
	var secretGens []generator
	writeSecret := func(name string, keys map[string]string) error {
		dir := filepath.Join(out, "secrets", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		g := generator{Name: name, Options: genOptions{DisableNameSuffixHash: true}}
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			if err := os.WriteFile(filepath.Join(dir, k), []byte(keys[k]), 0o600); err != nil {
				return err
			}
			g.Files = append(g.Files, k+"=secrets/"+name+"/"+k)
		}
		secretGens = append(secretGens, g)
		return nil
	}
	for _, s := range secrets(v) {
		keys := map[string]string{}
		for _, k := range s.keys {
			keys[k] = v.get(k)
		}
		if err := writeSecret(s.name, keys); err != nil {
			return err
		}
	}
	// Each connection's adapter token, which its pod and the controller mount.
	for _, conn := range cfg.Origins() {
		if err := writeSecret(adapterPrefix+conn, map[string]string{tokenKeyName: adapterToken(key, conn)}); err != nil {
			return err
		}
	}
	if err := os.Chmod(filepath.Join(out, "secrets"), 0o700); err != nil {
		return err
	}

	adapters, err := adapterPods(filepath.Join(out, "adapters"), repo, v, cfg)
	if err != nil {
		return err
	}

	main := newKustomization(v, base, "adapters")
	main.Labels = partOf()
	main.ConfigMapGenerator = []generator{
		// The controller and run pods mount it by this name (cluster.config_map), and
		// the kubelet updates it in place, so no hash suffix.
		{Name: configMapName, Files: []string{"config.yaml"}, Options: genOptions{DisableNameSuffixHash: true}},
		// A new name for every content change, immutable, so each run pins one. Never
		// apply with --prune: it would delete versions runs still pin.
		{Name: agentsName, Files: agentFiles, Options: genOptions{
			Immutable:   true,
			Labels:      map[string]string{agentsLabel: "true"},
			Annotations: map[string]string{"jingles.io/source-commit": commit},
		}},
	}
	main.SecretGenerator = secretGens
	peers := make([]any, len(v.depsCIDRs))
	for i, c := range v.depsCIDRs {
		peers[i] = map[string]any{"ipBlock": map[string]any{"cidr": c}}
	}
	agentOps := []op{{"add", "/spec/egress/-", map[string]any{
		"to":    []any{map[string]any{"ipBlock": map[string]any{"cidr": v.litellmCIDR}}},
		"ports": []any{map[string]any{"protocol": "TCP", "port": v.litellmPort}},
	}}}
	depsOps := []op{{"add", "/spec/egress/-", map[string]any{
		"to":    peers,
		"ports": []any{map[string]any{"protocol": "TCP", "port": 443}},
	}}}
	// Adapters reach the module proxy (as deps Jobs do) and their outside
	// systems on HTTPS.
	var adapterPeers []any
	for _, c := range slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(v.depsCIDRs), v.adapterCIDRs...)))) {
		adapterPeers = append(adapterPeers, map[string]any{"ipBlock": map[string]any{"cidr": c}})
	}
	adapterOps := []op{{"add", "/spec/egress/-", map[string]any{
		"to":    adapterPeers,
		"ports": []any{map[string]any{"protocol": "TCP", "port": 443}},
	}}}
	if v.dnsNamespace != baseDNSNamespace {
		// The first egress rule of these policies is DNS.
		dns := op{"replace", dnsSelectorPath, v.dnsNamespace}
		agentOps, depsOps, adapterOps = append(agentOps, dns), append(depsOps, dns), append(adapterOps, dns)
	}
	main.Patches = []patch{
		jsonPatch("NetworkPolicy", "jingles-agent-egress", agentOps...),
		jsonPatch("NetworkPolicy", "jingles-deps-egress", depsOps...),
		jsonPatch("NetworkPolicy", "jingles-adapter", adapterOps...),
		jsonPatch("PersistentVolumeClaim", pvcName, op{"add", "/spec/storageClassName", v.storageClass}),
		tokenMounts(cfg.Origins()),
	}

	verify := newKustomization(v, verifyDir)
	verify.Patches = []patch{jsonPatch("Job", "jingles-verify-agent",
		op{"replace", "/spec/template/spec/containers/0/env", []any{
			map[string]any{"name": "LITELLM_BASE_URL", "value": v.get("LITELLM_BASE_URL")},
			map[string]any{"name": "LITELLM_PORT", "value": fmt.Sprint(v.litellmPort)},
		}})}

	for dir, k := range map[string]kustomization{
		"": main, "adapters": adapters, "verify": verify,
	} {
		if err := writeKustomization(filepath.Join(out, dir), k); err != nil {
			return err
		}
	}
	return nil
}

// writeObjects writes Kubernetes objects as one YAML stream.
func writeObjects(file string, objs ...any) error {
	var buf bytes.Buffer
	buf.WriteString("# Generated by engine/deploy/configure; do not edit, re-run it.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	for _, o := range objs {
		if err := enc.Encode(o); err != nil {
			return err
		}
	}
	if err := enc.Close(); err != nil {
		return err
	}
	return os.WriteFile(file, buf.Bytes(), 0o644)
}

func writeKustomization(dir string, k kustomization) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("# Generated by engine/deploy/configure from jingles.env; do not edit, re-run it.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(k); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "kustomization.yaml"), buf.Bytes(), 0o644)
}
