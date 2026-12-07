package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/engine/check"
)

// Where an adapter pod finds what it is given, and what it serves on. Its
// DataDir, the runs, and its token are at the paths the controller sees.
const (
	adapterPrefix  = "jingles-adapter-"
	runtimeImage   = "jingles-adapter-runtime" // the image name the overlay pins
	sourceDir      = "/etc/jingles/adapter"    // the supervisor's default source.tar.gz is here
	secretsDir     = "/var/run/jingles/connections"
	adapterPort    = 8090
	adapterHealth  = 8091
	hostURL        = "http://jingles-controller-host:8083" // published before the controller is Ready
	sourceLabel    = "jingles.io/adapter-source"
	connLabel      = "jingles.io/connection"
	adapterSA      = "jingles-adapter"
	maxServiceName = 63 // a Service name is a DNS label
	// The key of a connection's token Secret, the file the controller reads
	// (the engine's host.TokenFile).
	tokenKeyName = "token"
)

// connDataDir is connection conn's DataDir, as the engine's host.DataDir
// gives it to the adapter.
func connDataDir(dataDir, conn string) string { return filepath.Join(dataDir, "adapters", conn) }

// defaultPod is an adapter pod's resources when its Info.Pod leaves them
// zero. The memory limit covers a cold build of the adapter (runtime/supervisor
// sets GOMEMLIMIT from it), whose largest package sets the peak;
// ADAPTER_MEMORY overrides the memory.
var defaultPod = adapter.Pod{
	Memory: adapter.Resource{Request: "256Mi", Limit: "512Mi"},
	CPU:    adapter.Resource{Request: "100m", Limit: "1"},
}

// tokenKey reads the key adapter tokens are derived from, creating it on the
// first render. Kept beside jingles.env, never in generated/ (which every render
// empties), so each connection's token stays the same across renders and an
// apply rotates nothing.
func tokenKey(file string, log io.Writer) ([]byte, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if err := os.WriteFile(file, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
			return nil, err
		}
		fmt.Fprintf(log, "configure: wrote %s, which the adapter tokens come from; keep it, and never commit it\n", file)
		return key, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) < 32 {
		return nil, fmt.Errorf("%s: want 64 hex digits; delete it to make a new key (and so new tokens)", file)
	}
	return key, nil
}

// adapterToken is connection conn's bearer token, which both its adapter and the
// controller's host API take.
func adapterToken(key []byte, conn string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("jingles-adapter-token\x00" + conn))
	return hex.EncodeToString(m.Sum(nil))
}

// tokenMounts mounts every connection's adapter token into the controller, at
// check.AdapterTokensDir/<connection>/token.
func tokenMounts(origins []string) patch {
	var ops []op
	for _, conn := range origins {
		vol := "token-" + conn
		ops = append(ops,
			op{"add", "/spec/template/spec/volumes/-", map[string]any{
				"name": vol, "secret": map[string]any{"secretName": adapterPrefix + conn},
			}},
			op{"add", "/spec/template/spec/containers/0/volumeMounts/-", map[string]any{
				"name": vol, "mountPath": check.AdapterTokensDir + "/" + conn, "readOnly": true,
			}})
	}
	return jsonPatch("Deployment", "jingles-controller", ops...)
}

// adapterPods writes the adapters overlay into dir: per adapter in use, its
// source ConfigMap; per connection (a built-in's too), its Deployment and
// Service.
func adapterPods(dir, repo string, v *values, cfg *check.Config) (kustomization, error) {
	k := kustomization{
		APIVersion: "kustomize.config.k8s.io/v1beta1", Kind: "Kustomization",
		Namespace: v.namespace, Labels: partOf(),
		Images: []image{{Name: runtimeImage, NewName: v.runtimeImage.name, NewTag: v.runtimeImage.tag, Digest: v.runtimeImage.digest}},
	}
	if err := os.MkdirAll(filepath.Join(dir, "source"), 0o755); err != nil {
		return k, err
	}
	adapters := cfg.Adapters()
	sources := map[string]string{}
	for _, name := range slices.Sorted(maps.Values(adapters)) {
		if sources[name] != "" {
			continue
		}
		tarball, err := sourceTarball(repo, name, toolPackages(v.adapters, name)...)
		if err != nil {
			return k, err
		}
		file := "source/" + name + ".tar.gz"
		if err := os.WriteFile(filepath.Join(dir, file), tarball, 0o644); err != nil {
			return k, err
		}
		// Named by its content and immutable, as the agents ConfigMap is: a
		// change rolls the adapter's pods, and the old one stays for a rollback.
		sources[name] = adapterPrefix + name + "-" + sourceHash(tarball)
		k.ConfigMapGenerator = append(k.ConfigMapGenerator, generator{
			Name: sources[name], Files: []string{"source.tar.gz=" + file},
			Options: genOptions{DisableNameSuffixHash: true, Immutable: true, Labels: map[string]string{sourceLabel: name}},
		})
	}
	for _, conn := range cfg.Origins() {
		name := adapterPrefix + conn
		if len(name) > maxServiceName {
			return k, fmt.Errorf("connection %s: its Service %s is longer than %d characters; shorten the name", conn, name, maxServiceName)
		}
		var secrets map[string]string
		if cn := cfg.Connections[conn]; cn != nil {
			secrets = cn.Secrets
		}
		file := conn + ".yaml"
		inf, _ := info(v.adapters, adapters[conn])
		objs := []any{
			adapterDeployment(conn, inf, sources[adapters[conn]], secrets, cfg.Cluster.DataDir, toolsRetain(cfg), v),
			adapterService(conn),
		}
		if err := writeObjects(filepath.Join(dir, file), objs...); err != nil {
			return k, err
		}
		k.Resources = append(k.Resources, file)
	}
	return k, nil
}

// toolsRetain is how long an adapter pod keeps run-pod tools after they stop
// being current: past the longest a run lasts, limits.agent_timeout plus the
// engine's grace, with room for a pod that waited to start, since a run
// mounts the tools it pinned at launch.
func toolsRetain(cfg *check.Config) time.Duration {
	return time.Duration(cfg.Limits.AgentTimeout) + time.Hour
}

// adapterDeployment runs connection conn's adapter from its source ConfigMap,
// with only conn's Secrets and token. A new source is a new pod spec: the new
// pod turns ready only once its build and self-check pass, and until then the
// old one keeps serving (maxUnavailable 0).
func adapterDeployment(conn string, inf rpc.Info, source string, secrets map[string]string, dataDir string, retain time.Duration, v *values) map[string]any {
	adp, d := inf.Name, inf.Pod
	if d.Memory == (adapter.Resource{}) {
		d.Memory = defaultPod.Memory
	}
	if d.CPU == (adapter.Resource{}) {
		d.CPU = defaultPod.CPU
	}
	if m, ok := v.adapterMemory[adp]; ok {
		d.Memory = m
	}
	labels := map[string]string{"app.kubernetes.io/name": "jingles", "jingles.io/role": "adapter", connLabel: conn}
	data := connDataDir(dataDir, conn)
	cache := core.AdapterCacheDir(dataDir, conn)
	tokenDir := check.AdapterTokensDir + "/" + conn
	env := []any{
		envVar("JINGLES_RUNTIME_ADAPTER", adp),
		envVar("JINGLES_RUNTIME_CACHE", cache),
		envVar("JINGLES_RUNTIME_TOOLS_RETAIN", retain.String()),
		envVar("JINGLES_RUNTIME_SOURCE", sourceDir+"/source.tar.gz"),
		envVar("JINGLES_ADAPTER_CONNECTION", conn),
		envVar("JINGLES_ADAPTER_TOKEN_FILE", tokenDir+"/"+tokenKeyName),
		envVar("JINGLES_HOST_URL", hostURL),
	}
	mounts := []any{
		mount("source", sourceDir, true),
		mount("token", tokenDir, true),
		subPath("data", data, rel(dataDir, data), false),
		subPath("data", cache, rel(dataDir, cache), false),
		mount("tmp", "/tmp", false),
		mount("home", "/home/jingles", false),
	}
	dirs := []string{data, cache}
	if d.ReadRuns {
		runs := filepath.Join(dataDir, "runs")
		mounts = append(mounts, subPath("data", runs, rel(dataDir, runs), true))
		dirs = append(dirs, runs)
	}
	volumes := []any{
		map[string]any{"name": "source", "configMap": map[string]any{"name": source}},
		map[string]any{"name": "token", "secret": map[string]any{"secretName": adapterPrefix + conn}},
		map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": pvcName}},
		map[string]any{"name": "tmp", "emptyDir": map[string]any{}},
		map[string]any{"name": "home", "emptyDir": map[string]any{}},
	}
	if len(secrets) > 0 {
		env = append(env, envVar("JINGLES_ADAPTER_SECRETS_DIR", secretsDir))
	}
	// The connection's Secrets, one directory per role, as serve.ReadSecrets reads
	// them; no other connection's.
	for _, role := range slices.Sorted(maps.Keys(secrets)) {
		vol := check.SecretVolume(conn, role)
		volumes = append(volumes, map[string]any{"name": vol, "secret": map[string]any{"secretName": secrets[role]}})
		mounts = append(mounts, mount(vol, secretsDir+"/"+conn+"/"+role, true))
	}
	// What the adapter takes from Secrets in its environment (Info.Pod.Env).
	for _, e := range d.Env {
		if e.Connection != "" && e.Connection != conn {
			continue
		}
		ref := map[string]any{"name": e.Secret, "key": e.Key}
		if e.Optional {
			ref["optional"] = true
		}
		env = append(env, map[string]any{"name": e.Name, "valueFrom": map[string]any{"secretKeyRef": ref}})
	}
	restricted := map[string]any{
		"allowPrivilegeEscalation": false,
		"readOnlyRootFilesystem":   true,
		"capabilities":             map[string]any{"drop": []any{"ALL"}},
	}
	// The PVC's subPaths must exist before they are mounted, or the kubelet makes
	// them owned by root. This container mounts the whole PVC to make them, from
	// the runtime image, with no adapter code and no Secret.
	mkdirs := map[string]any{
		"name": "dirs", "image": runtimeImage, "imagePullPolicy": "IfNotPresent",
		"command":         []any{"sh", "-ec", `umask 002; mkdir -p "$@"`, "dirs"},
		"args":            toAny(dirs),
		"resources":       resources(adapter.Resource{Request: "32Mi", Limit: "64Mi"}, adapter.Resource{Request: "10m", Limit: "100m"}),
		"securityContext": restricted,
		"volumeMounts":    []any{mount("data", dataDir, false)},
	}
	return map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": adapterPrefix + conn, "labels": labels},
		"spec": map[string]any{
			"replicas": 1,
			"strategy": map[string]any{"type": "RollingUpdate", "rollingUpdate": map[string]any{"maxUnavailable": 0, "maxSurge": 1}},
			"selector": map[string]any{"matchLabels": labels},
			"template": map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"serviceAccountName":           adapterSA,
					"automountServiceAccountToken": false,
					"enableServiceLinks":           false,
					"securityContext":              map[string]any{"runAsNonRoot": true, "seccompProfile": map[string]any{"type": "RuntimeDefault"}},
					"initContainers":               []any{mkdirs},
					"containers": []any{map[string]any{
						"name": "adapter", "image": runtimeImage, "imagePullPolicy": "IfNotPresent",
						"env": env,
						"ports": []any{
							map[string]any{"name": "rpc", "containerPort": adapterPort},
							map[string]any{"name": "health", "containerPort": adapterHealth},
						},
						// /readyz answers only while the built adapter does; a failed
						// build stays unready (and alive) rather than crash looping.
						"readinessProbe": map[string]any{
							"httpGet": map[string]any{"path": "/readyz", "port": "health"}, "periodSeconds": 5, "timeoutSeconds": 3,
						},
						"livenessProbe": map[string]any{
							"httpGet": map[string]any{"path": "/healthz", "port": "health"}, "periodSeconds": 20, "timeoutSeconds": 5, "failureThreshold": 3,
						},
						"resources":       resources(d.Memory, d.CPU),
						"securityContext": restricted,
						"volumeMounts":    mounts,
					}},
					"volumes": volumes,
				},
			},
		},
	}
}

// adapterService is where the controller reaches conn's adapter
// (cluster.adapter_url).
func adapterService(conn string) map[string]any {
	return map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": adapterPrefix + conn},
		"spec": map[string]any{
			"selector": map[string]any{"app.kubernetes.io/name": "jingles", "jingles.io/role": "adapter", connLabel: conn},
			"ports":    []any{map[string]any{"name": "rpc", "port": adapterPort, "targetPort": "rpc"}},
		},
	}
}

func envVar(name, value string) map[string]any { return map[string]any{"name": name, "value": value} }

func mount(name, path string, readOnly bool) map[string]any {
	m := map[string]any{"name": name, "mountPath": path}
	if readOnly {
		m["readOnly"] = true
	}
	return m
}

func subPath(name, path, sub string, readOnly bool) map[string]any {
	m := mount(name, path, readOnly)
	m["subPath"] = sub
	return m
}

func rel(base, p string) string {
	r, _ := filepath.Rel(base, p)
	return filepath.ToSlash(r)
}

func resources(mem, cpu adapter.Resource) map[string]any {
	return map[string]any{
		"requests": map[string]any{"cpu": cpu.Request, "memory": mem.Request},
		"limits":   map[string]any{"cpu": cpu.Limit, "memory": mem.Limit},
	}
}

func toAny(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}
