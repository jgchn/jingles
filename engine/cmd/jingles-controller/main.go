// Command jingles-controller is the Go controller: one process that watches
// config.yaml and the agents ConfigMaps, runs the engine loop, and serves
// api-proxy (agent pods' only way to GitHub), the sandbox API, and /healthz for
// the kubelet. Nothing else accepts inbound traffic. SIGTERM shuts it down
// gracefully; if any loop or server dies, it exits nonzero so Kubernetes
// restarts it.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	ghadapter "github.com/jgchn/jingles/engine/internal/adapter/github"
	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/adapter/github/ghapi"
	"github.com/jgchn/jingles/engine/internal/adapter/github/mirror"
	"github.com/jgchn/jingles/engine/internal/adapter/github/push"
	"github.com/jgchn/jingles/engine/internal/adapter/github/review"
	"github.com/jgchn/jingles/engine/internal/adapter/jingles"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/alert"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/engine"
	"github.com/jgchn/jingles/engine/internal/host"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/llm"
	"github.com/jgchn/jingles/engine/internal/proxy"
	"github.com/jgchn/jingles/engine/internal/sandbox"
	"github.com/jgchn/jingles/engine/internal/store"
	"github.com/jgchn/jingles/engine/internal/verify"
)

// DBFile is the engine's database under cluster.data_dir, as today's jingles.db.
const DBFile = "jingles.db"

// shutdownGrace bounds a graceful shutdown of the servers.
const shutdownGrace = 10 * time.Second

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := serve(ctx, options{log: log}); err != nil {
		log.Error("controller stopped", "err", err)
		os.Exit(1)
	}
}

// options are what tests replace: everything else comes from config and env.
type options struct {
	configPath string               // "" means $JINGLES_CONFIG, else the default path
	kube       kubernetes.Interface // nil means the in-cluster client
	githubURL  string               // "" means api.github.com
	log        *slog.Logger
}

// serve runs the controller until ctx ends (nil) or a loop or server dies (its
// error).
func serve(ctx context.Context, o options) error {
	log := o.log
	path := o.configPath
	if path == "" {
		path = os.Getenv(config.EnvConfig)
	}
	if path == "" {
		path = config.DefaultConfigPath
	}
	watcher, first, err := config.NewWatcher(path)
	if err != nil {
		return err
	}
	var current atomic.Pointer[config.Config]
	current.Store(first)
	cfg := current.Load
	clock := core.SystemClock{}

	st, err := store.Open(ctx, filepath.Join(first.Cluster.DataDir, DBFile))
	if err != nil {
		return fmt.Errorf("opening the store: %w", err)
	}
	defer st.Close()

	// Alerts: pings go straight to the sink, through alerts.connection's
	// Notifier; engine problems at most hourly per kind. conns is set below.
	var conns *engadapter.Connections
	sink := &alert.Sink{Config: cfg, Log: log, Notifier: func(ctx context.Context, conn string) (adapter.Notifier, error) {
		return conns.Notifier(ctx, conn)
	}}
	alerts := &alert.Limited{Sink: sink, Store: st, Clock: clock}
	sendAlert := func(kind, text string) {
		if err := alerts.Send(context.WithoutCancel(ctx), core.Alert{Kind: kind, Text: text}); err != nil {
			log.Error("sending an alert", "kind", kind, "err", err)
		}
	}

	mirrors := &mirror.Mirrors{DataDir: first.Cluster.DataDir}
	// Each connection is opened once, with one client; the GitHub adapter gets
	// what it uses from the controller through its Host.
	ghHost := ghadapter.Host{
		Store: st, Mirrors: mirrors, Clock: clock,
		Reviews: func(api ghadapter.API) adapter.Upkeep { return reviewDelivery(api, st, sendAlert, clock, log) },
	}
	conns = &engadapter.Connections{
		Connection: func(name string) (string, adapter.Connection, error) {
			adp, c, ok := cfg().AdapterConnection(name)
			if !ok {
				return "", c, fmt.Errorf("no connection %q in config.yaml", name)
			}
			var err error
			if c.Secrets, err = connectionSecrets(config.ConnectionSecretsDir, cfg(), name); err != nil {
				return "", c, err
			}
			if o.githubURL != "" && adp == ghadapter.Name {
				c.Settings["api_url"] = o.githubURL
			}
			return adp, c, nil
		},
		// The jingles connection reads the store; no other is answered on it.
		Host: func(name string) adapter.Host {
			if name == jingles.Name {
				return host.ReadsOnly{StoreReads: host.StoreReads{Store: st}}
			}
			return nil
		},
	}

	kube := o.kube
	if kube == nil {
		rc, err := rest.InClusterConfig()
		if err != nil {
			return fmt.Errorf("kubernetes config: %w", err)
		}
		if kube, err = kubernetes.NewForConfig(rc); err != nil {
			return err
		}
	}
	ns := first.Namespace
	sets := k8s.NewAgentSets(kube, ns, first.Cluster.AgentsLabel, func(cm string, err error) {
		sendAlert("config", fmt.Sprintf("agents ConfigMap %s: %v", cm, err))
	})
	if err := sets.Start(ctx); err != nil {
		return err
	}
	launcher := &k8s.Launcher{Client: kube, Namespace: ns, Config: cfg}
	llmClient := &llm.Client{Config: cfg, Key: os.Getenv(config.EnvLiteLLMKey)}
	// A github connection opens with its API (the GitHub half of api-proxy) over
	// the same client as its Source.
	apiDeps := ghapi.Deps{
		Store: st, Judge: llm.Judge{Client: llmClient},
		Verifier:  &verify.Verifier{Client: kube, Namespace: ns, Config: cfg},
		AgentSets: pinnedSet(sets), Clock: clock, Log: log,
	}
	// The push built-in answers the GitHub API's /<connection>/push. It is made
	// here because it builds on ghapi's refusals; TODO: fold both into the adapter.
	pusher := func(client *ghclient.Client, token string) ghapi.Pusher {
		return &push.Pusher{Store: st, GitHub: client, Mirrors: mirrors, Token: token, BranchPattern: issueBranch}
	}
	conns.Open = func(ctx context.Context, adp string, c adapter.Connection) (any, error) {
		if adp == ghadapter.Name {
			return ghapi.Open(ctx, c, ghHost, apiDeps, pusher)
		}
		return engadapter.Open(ctx, adp, c)
	}
	px := proxy.New(proxy.Deps{
		Store: st, Config: cfg, AgentSets: pinnedSet(sets), Clock: clock, Log: log,
		API: func(ctx context.Context, conn string) (adapter.API, error) {
			h, err := conns.Handle(ctx, conn)
			if err != nil {
				return nil, err
			}
			api, ok := h.(adapter.API)
			if !ok {
				return nil, fmt.Errorf("connection %s takes no calls", conn)
			}
			return api, nil
		},
	})
	eng := engine.New(engine.Deps{
		Store: st, Sources: conns, Launcher: launcher, Agents: sets, Config: cfg,
		Gate:           llmClient,
		ReconcileProxy: px.Reconcile,
		Alerts:         alerts, Pings: sink, Clock: clock, Log: log,
	})
	// Settle what a crash left before api-proxy takes calls or a run starts.
	if err := eng.Start(ctx); err != nil {
		return fmt.Errorf("startup reconcile: %w", err)
	}

	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	c := first.Cluster
	servers := []*http.Server{
		{Addr: port(c.HealthPort), Handler: health},
		{Addr: port(c.APIProxyPort), Handler: px},
		{Addr: port(c.SandboxAPIPort), Handler: sandbox.New(kube, ns, cfg, st, sets).Handler()},
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var lns []net.Listener
	for _, s := range servers {
		ln, err := net.Listen("tcp", s.Addr)
		if err != nil {
			for _, l := range lns {
				l.Close()
			}
			return err
		}
		lns = append(lns, ln)
	}
	died := make(chan error, len(servers)+2)
	for i, s := range servers {
		go func() {
			if err := s.Serve(lns[i]); !errors.Is(err, http.ErrServerClosed) {
				died <- fmt.Errorf("server on %s: %w", s.Addr, err)
			}
		}()
	}
	go func() {
		watcher.Run(ctx, config.PollInterval, func(c *config.Config) {
			current.Store(c)
			log.Info("config.yaml reloaded")
		}, func(err error) { sendAlert("config", err.Error()) })
		died <- loopEnded(ctx, "config watcher")
	}()
	engineDone := make(chan struct{})
	go func() {
		defer close(engineDone)
		err := eng.Run(ctx, engine.Tick)
		if !errors.Is(err, context.Canceled) {
			died <- fmt.Errorf("engine loop: %w", err)
			return
		}
		died <- loopEnded(ctx, "engine loop")
	}()
	log.Info("controller started", "namespace", ns, "repos", first.Repos(config.ConnGitHub))

	var failure error
	select {
	case <-ctx.Done():
	case failure = <-died:
	}
	if failure != nil {
		log.Error("shutting down", "err", failure)
	} else {
		log.Info("shutting down")
	}
	cancel()
	shutdown, done := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer done()
	for _, s := range servers {
		s.Shutdown(shutdown)
	}
	// The step in flight finishes runs it collected (under WithoutCancel), so
	// their ends are carried out before the process goes.
	select {
	case <-engineDone:
	case <-shutdown.Done():
		log.Warn("the engine loop did not stop in time; Start carries out any end it left")
	}
	return failure
}

// loopEnded is nil when a loop stopped because the controller is shutting down,
// and an error when it stopped on its own.
func loopEnded(ctx context.Context, name string) error {
	if ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("%s exited", name)
}

func port(p int) string { return ":" + strconv.Itoa(p) }

// pinnedSet is api-proxy's view of the agents ConfigMaps: the one a run pinned.
func pinnedSet(sets *k8s.AgentSets) func(string) (*agentfile.Set, error) {
	return func(name string) (*agentfile.Set, error) {
		s, ok := sets.Lookup(name)
		if !ok {
			return nil, fmt.Errorf("agents ConfigMap %q is gone or invalid", name)
		}
		return s, nil
	}
}

// issueBranch is the branch a create-ref push may make: jingles/issue-<n> for an
// issue, as today's issue implementer; none for anything else.
func issueBranch(run *core.Run) *regexp.Regexp {
	if run.Subject.Kind != core.KindIssue {
		return nil
	}
	return regexp.MustCompile(`^jingles/issue-` + strconv.Itoa(ghclient.RefOf(run.Subject).Number) + `$`)
}

// connectionSecrets reads connection name's Secrets from their mounts under dir,
// one directory per role holding the Secret's one key. The github connection
// falls back to the environment for a role not mounted, as deploys before
// connections set it, and takes its optional public token from there.
func connectionSecrets(dir string, cfg *config.Config, name string) (map[string][]byte, error) {
	out := map[string][]byte{}
	var roles []string
	if cn := cfg.Connections[name]; cn != nil {
		roles = slices.Sorted(maps.Keys(cn.Secrets))
	}
	for _, role := range roles {
		v, err := readSecret(filepath.Join(dir, name, role))
		if err != nil {
			return nil, fmt.Errorf("connection %s, secret %s: %w", name, role, err)
		}
		if v != nil {
			out[role] = v
		}
	}
	if name == config.ConnGitHub {
		for role, env := range map[string]string{"write": config.EnvGitHubToken, "read": config.EnvGitHubRead, "public": config.EnvGitHubPublic} {
			if v := os.Getenv(env); out[role] == nil && v != "" {
				out[role] = []byte(v)
			}
		}
	}
	return out, nil
}

// readSecret is the one key of a mounted Secret, nil when it is not mounted.
// Kubernetes adds dot entries (..data) beside the keys, which are skipped.
func readSecret(dir string) ([]byte, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			keys = append(keys, e.Name())
		}
	}
	if len(keys) != 1 {
		return nil, fmt.Errorf("want one key in %s, found %d", dir, len(keys))
	}
	v, err := os.ReadFile(filepath.Join(dir, keys[0]))
	return bytes.TrimSpace(v), err
}

// reviewDelivery is review delivery over a github connection's client: the
// GitHub adapter's Upkeep, and its API's built-in for posting reviews.
func reviewDelivery(api ghadapter.API, st *store.Store, alert func(kind, text string), clock core.Clock, log *slog.Logger) *review.Delivery {
	client, _ := api.(*ghclient.Client)
	return &review.Delivery{Store: st, GitHub: client, Alert: alert, Clock: clock, Log: log}
}
