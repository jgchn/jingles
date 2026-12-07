// Package supervisor runs one connection's adapter in an adapter pod from the
// source its ConfigMap holds. It unpacks the ConfigMap's source.tar.gz
// (adapters/<name>/ and adapterkit/, laid out as in the repo), builds
// adapters/<name> into a cache on the PVC keyed by the source hash (a restart
// with the same source does not build again), runs the binary with -self-check
// to check its interface version and schemas, builds the run-pod tools its
// Info lists into CacheDir/tools/<key> and points CacheDir/tools/current there
// (what the controller pins a run's tools to), and then runs it as a child,
// forwarding SIGTERM and exiting with its status.
//
// Readiness is the supervisor's own health port, since the adapter's /v1/info
// needs the connection's token, which a kubelet probe cannot send: /readyz
// answers 200 only while the child answers /v1/info with that token, and
// /healthz answers 200 while the supervisor runs. So a build or self-check
// that fails leaves the pod running but never ready: the Deployment's rollout
// stalls and the old pod keeps serving (validate, then activate). The
// supervisor then alerts once through the controller's host API and waits for
// SIGTERM rather than exiting, so the pod does not crash-loop.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapterkit/serve"
)

// The environment FromEnv reads, beside serve's (the token file, the
// connection, the host API, and the adapter's address), which the child reads
// too.
const (
	// EnvAdapter names the adapter to build: adapters/<name> in the source.
	EnvAdapter = "JINGLES_RUNTIME_ADAPTER"
	// EnvSource is the mounted source tarball; DefaultSource when unset.
	EnvSource = "JINGLES_RUNTIME_SOURCE"
	// EnvCache is the PVC directory for built binaries (bin/), built tools
	// (tools/, core.ToolsDir), and, unless
	// GOCACHE or GOMODCACHE say otherwise, the Go build and module caches
	// (gocache/, gomod/).
	EnvCache = "JINGLES_RUNTIME_CACHE"
	// EnvWork is where the source is unpacked; a directory under the temp
	// dir when unset.
	EnvWork = "JINGLES_RUNTIME_WORK"
	// EnvHealthAddr is the health port's address; DefaultHealthAddr when unset.
	EnvHealthAddr = "JINGLES_RUNTIME_HEALTH_ADDR"
	// EnvToolsRetain is how long a tools directory stays after it stops being
	// current, a Go duration; DefaultToolsRetain when unset. It must be past
	// the longest a run may last, since a run mounts the key it pinned at launch.
	EnvToolsRetain = "JINGLES_RUNTIME_TOOLS_RETAIN"
)

const (
	DefaultSource     = "/etc/jingles/adapter/source.tar.gz"
	DefaultHealthAddr = ":8091"
	// DefaultToolsRetain is well past any run's timeout.
	DefaultToolsRetain = 24 * time.Hour
	// AlertKind is the kind of the alert a failed build or self-check sends.
	AlertKind = "adapter"
	// alertLines is how much of a build's output the alert carries.
	alertLines = 20
)

// Config is one supervisor's run.
type Config struct {
	Adapter     string // adapters/<Adapter> in the source
	Source      string // the source tarball
	WorkDir     string // emptied, then the source is unpacked in WorkDir/src
	CacheDir    string // built binaries, in CacheDir/bin, and tools, in CacheDir/tools
	GoCache     string
	GoModCache  string
	HealthAddr  string
	AdapterAddr string // where the child listens, for readiness
	TokenFile   string
	Connection  string
	HostURL     string // the controller's host API; empty sends no alert
	Log         *slog.Logger
	// AlertRetry is how long to wait before sending a failed alert again.
	AlertRetry time.Duration
	// ToolsRetain is how long a tools directory stays after it stops being
	// current (EnvToolsRetain).
	ToolsRetain time.Duration

	cgroupMemoryMax string
}

// FromEnv is the Config the pod's environment describes.
func FromEnv() (Config, error) {
	c := Config{
		Adapter:         os.Getenv(EnvAdapter),
		Source:          envOr(EnvSource, DefaultSource),
		WorkDir:         envOr(EnvWork, filepath.Join(os.TempDir(), "jingles-adapter")),
		CacheDir:        os.Getenv(EnvCache),
		HealthAddr:      envOr(EnvHealthAddr, DefaultHealthAddr),
		AdapterAddr:     envOr(serve.EnvAddr, serve.DefaultAddr),
		TokenFile:       os.Getenv(serve.EnvTokenFile),
		Connection:      os.Getenv(serve.EnvConnection),
		HostURL:         os.Getenv(serve.EnvHostURL),
		Log:             slog.Default(),
		AlertRetry:      30 * time.Second,
		ToolsRetain:     DefaultToolsRetain,
		cgroupMemoryMax: "/sys/fs/cgroup/memory.max",
	}
	if c.Adapter == "" || c.CacheDir == "" {
		return c, fmt.Errorf("%s and %s must be set", EnvAdapter, EnvCache)
	}
	if v := os.Getenv(EnvToolsRetain); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return c, fmt.Errorf("%s: want a positive duration, got %q", EnvToolsRetain, v)
		}
		c.ToolsRetain = d
	}
	c.GoCache = envOr("GOCACHE", filepath.Join(c.CacheDir, "gocache"))
	c.GoModCache = envOr("GOMODCACHE", filepath.Join(c.CacheDir, "gomod"))
	return c, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func (c *Config) srcDir() string { return filepath.Join(c.WorkDir, "src") }

// Main runs the supervisor from the environment and exits with the adapter's
// status.
func Main() {
	c, err := FromEnv()
	if err != nil {
		slog.Error("adapter runtime", "err", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	os.Exit(c.Run(ctx))
}

// Run prepares the adapter and runs it until it exits, returning its exit
// status. When ctx ends (SIGTERM) the child gets SIGTERM and Run returns once
// it has exited. If preparing fails, Run alerts and waits for ctx, returning
// 0, without ever turning ready.
func (c *Config) Run(ctx context.Context) int {
	var child atomic.Bool
	health := &http.Server{Handler: c.healthHandler(&child), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", c.HealthAddr)
	if err != nil {
		c.Log.Error("adapter runtime: health port", "err", err)
		return 2
	}
	go func() { _ = health.Serve(ln) }()
	defer health.Close()

	bin, err := c.prepare(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return 0
		}
		c.Log.Error("adapter runtime: not starting the adapter", "adapter", c.Adapter, "connection", c.Connection, "err", err)
		c.alert(ctx, err)
		<-ctx.Done()
		return 0
	}
	return c.runChild(ctx, bin, &child)
}

// prepare unpacks, builds, and self-checks the source, and builds its tools,
// returning the binary.
func (c *Config) prepare(ctx context.Context) (string, error) {
	f, err := os.Open(c.Source)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := os.RemoveAll(c.WorkDir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(c.WorkDir, 0o755); err != nil {
		return "", err
	}
	hash, err := Unpack(f, c.srcDir())
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(c.srcDir(), "adapters", c.Adapter, "go.mod")); err != nil {
		return "", fmt.Errorf("source has no adapters/%s/go.mod", c.Adapter)
	}
	key := cacheKey(hash)
	start := time.Now()
	bin, cached, err := c.build(ctx, key)
	if err != nil {
		return "", err
	}
	c.Log.Info("adapter runtime: built", "adapter", c.Adapter, "source", hash[:12], "cached", cached, "took", time.Since(start).Round(time.Millisecond))
	info, err := c.selfCheck(ctx, bin)
	if err != nil {
		return "", err
	}
	start = time.Now()
	cached, err = c.buildTools(ctx, key, info.Tools)
	if err != nil {
		return "", err
	}
	if len(info.Tools) > 0 {
		c.Log.Info("adapter runtime: built tools", "adapter", c.Adapter, "tools", len(info.Tools), "cached", cached, "took", time.Since(start).Round(time.Millisecond))
	}
	return bin, nil
}

// alert sends one alert for err through the host API, trying again every
// AlertRetry until it is delivered or ctx ends (the controller may be down
// or rolling too).
func (c *Config) alert(ctx context.Context, err error) {
	if c.HostURL == "" {
		return
	}
	token, rerr := os.ReadFile(c.TokenFile)
	if rerr != nil {
		c.Log.Error("adapter runtime: cannot alert", "err", rerr)
		return
	}
	text := fmt.Sprintf("adapter %s for connection %s did not start: %s", c.Adapter, c.Connection, firstLines(err.Error(), alertLines))
	caller := rpc.Caller{URL: c.HostURL, Token: strings.TrimSpace(string(token)), HTTP: &http.Client{Timeout: 30 * time.Second}}
	for {
		aerr := caller.Call(ctx, rpc.PathAlert, nil, rpc.AlertRequest{Kind: AlertKind, Text: text}, nil)
		if aerr == nil {
			return
		}
		c.Log.Warn("adapter runtime: alert not sent", "err", aerr)
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.AlertRetry):
		}
	}
}

// runChild runs bin until it exits, forwarding SIGTERM when ctx ends, and
// returns its exit status (128 plus the signal when a signal ended it).
func (c *Config) runChild(ctx context.Context, bin string, started *atomic.Bool) int {
	cmd := exec.Command(bin)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		c.Log.Error("adapter runtime: starting the adapter", "err", err)
		return 1
	}
	started.Store(true)
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGTERM)
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return exit.ExitCode()
	default:
		c.Log.Error("adapter runtime: adapter", "err", err)
		return 1
	}
}

// healthHandler serves /healthz, and /readyz, which asks the child's
// /v1/info once it has started.
func (c *Config) healthHandler(started *atomic.Bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !started.Load() {
			http.Error(w, "the adapter is not running", http.StatusServiceUnavailable)
			return
		}
		if err := c.childReady(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// childReady asks the child for its Info with the connection's token.
func (c *Config) childReady(ctx context.Context) error {
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var info rpc.Info
	caller := rpc.Caller{URL: "http://" + localAddr(c.AdapterAddr), Token: strings.TrimSpace(string(token))}
	if err := caller.Call(ctx, rpc.PathInfo, nil, nil, &info); err != nil {
		return err
	}
	if info.Name != c.Adapter {
		return fmt.Errorf("the adapter reports %q", info.Name)
	}
	return nil
}

// localAddr is addr, a listen address, as one to dial on this host.
func localAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}
