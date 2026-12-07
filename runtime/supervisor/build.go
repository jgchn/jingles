package supervisor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/rpc"
)

// cacheKey is what a cached binary is filed under: the source hash and the Go
// that builds it, so a new runtime image does not run binaries an older
// toolchain built.
func cacheKey(srcHash string) string {
	h := sha256.Sum256([]byte(srcHash + "\x00" + runtime.Version() + "\x00" + runtime.GOOS + "/" + runtime.GOARCH))
	return hex.EncodeToString(h[:16])
}

// build returns the adapter's binary for the source unpacked in c.WorkDir,
// from c.CacheDir when a pod built it before. Otherwise it builds into a
// temporary file and renames it into place, so a reader never sees a partial
// binary and two pods building the same source at once both succeed (the
// second rename swaps in an identical file).
func (c *Config) build(ctx context.Context, key string) (string, bool, error) {
	bin := filepath.Join(c.CacheDir, "bin", c.Adapter+"-"+key)
	if fi, err := os.Stat(bin); err == nil && fi.Mode().IsRegular() {
		return bin, true, nil
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return "", false, err
	}
	tmp := bin + ".tmp-" + rand.Text()
	defer os.Remove(tmp)
	cmd := exec.CommandContext(ctx, "go", "build", "-o", tmp, ".")
	cmd.Dir = filepath.Join(c.srcDir(), "adapters", c.Adapter)
	cmd.Env = c.goEnv()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return "", false, &buildError{err: err, output: out.String()}
	}
	if err := os.Rename(tmp, bin); err != nil {
		return "", false, err
	}
	return bin, false, nil
}

// buildError is a failed go build with what it printed.
type buildError struct {
	err    error
	output string
}

func (e *buildError) Error() string {
	return fmt.Sprintf("go build: %v\n%s", e.err, strings.TrimSpace(e.output))
}

// goEnv is the go command's environment: the pod's, with the build settings
// the image's own builds use, the caches on the PVC, and GOMAXPROCS and
// GOMEMLIMIT so that the compilers running at once stay within the
// container's memory. GOMEMLIMIT is a soft limit, so a package that needs more
// still builds; it only makes each compiler collect sooner.
func (c *Config) goEnv() []string {
	env := []string{
		"GOFLAGS=-trimpath", "CGO_ENABLED=0", "GOTOOLCHAIN=local", "GOWORK=off",
		"GOCACHE=" + c.GoCache, "GOMODCACHE=" + c.GoModCache,
	}
	procs := runtime.GOMAXPROCS(0) // the cgroup's CPU limit, as the runtime reads it
	if v := os.Getenv("GOMAXPROCS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			procs = n
		}
	}
	env = append(env, "GOMAXPROCS="+strconv.Itoa(procs))
	if os.Getenv("GOMEMLIMIT") == "" {
		if limit := c.memoryLimit(); limit > 0 {
			env = append(env, "GOMEMLIMIT="+strconv.FormatInt(limit*3/4/int64(procs), 10))
		}
	}
	return append(withoutKeys(os.Environ(), env), env...)
}

// memoryLimit is the container's memory limit in bytes from cgroup v2, or 0
// when there is none.
func (c *Config) memoryLimit() int64 {
	b, err := os.ReadFile(c.cgroupMemoryMax)
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil { // "max"
		return 0
	}
	return n
}

// withoutKeys is env without the variables set in override.
func withoutKeys(env, override []string) []string {
	keys := map[string]bool{}
	for _, kv := range override {
		k, _, _ := strings.Cut(kv, "=")
		keys[k] = true
	}
	var out []string
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !keys[k] {
			out = append(out, kv)
		}
	}
	return out
}

// selfCheck runs bin -self-check and returns the Info it prints, refusing an
// interface version other than the one this supervisor was built with, an
// adapter other than c.Adapter, or schemas that are not well formed.
func (c *Config) selfCheck(ctx context.Context, bin string) (rpc.Info, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-self-check")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	var info rpc.Info
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		return info, fmt.Errorf("self-check: %v, printed no info: %w\n%s", runErr, err, strings.TrimSpace(stderr.String()))
	}
	if info.InterfaceVersion != rpc.InterfaceVersion {
		return info, fmt.Errorf("self-check: adapter %s is built against interface version %d, this runtime runs %d", info.Name, info.InterfaceVersion, rpc.InterfaceVersion)
	}
	if info.Name != c.Adapter {
		return info, fmt.Errorf("self-check: the binary built from adapters/%s reports adapter %q", c.Adapter, info.Name)
	}
	if runErr != nil {
		return info, fmt.Errorf("self-check: %w\n%s", runErr, strings.TrimSpace(stderr.String()))
	}
	if err := info.Validate(); err != nil {
		return info, fmt.Errorf("self-check: %w", err)
	}
	return info, nil
}

// firstLines is s cut to its first n lines.
func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines[n] = "..."
	}
	return strings.Join(lines, "\n")
}
