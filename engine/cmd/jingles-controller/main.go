// Command jingles-controller is the Go controller: one process that watches
// config.yaml and the agents ConfigMaps, runs the engine loop, and serves
// api-proxy (agent pods' only way to GitHub), the sandbox API, the host API
// (adapters' calls back, by their connection's token), and /healthz for the
// kubelet. Nothing else accepts inbound traffic. SIGTERM shuts it down
// gracefully; if any loop or server dies, it exits nonzero so Kubernetes
// restarts it.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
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
	if err := serve(ctx, options{log: log, local: os.Getenv(EnvAdapters) != AdaptersRemote}); err != nil {
		log.Error("controller stopped", "err", err)
		os.Exit(1)
	}
}

// options are what tests replace: everything else comes from config and env.
type options struct {
	configPath string               // "" means $JINGLES_CONFIG, else the default path
	kube       kubernetes.Interface // nil means the in-cluster client
	// connection, when set, changes each connection before it opens (a test
	// points GitHub's api_url at a fake).
	connection func(*adapter.Connection)
	tokensDir  string // "" means config.AdapterTokensDir
	// local runs the compiled-in adapters in this process (local.go) instead of
	// reaching each connection's at cluster.adapter_url.
	local bool
	log   *slog.Logger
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
	// The config runs on is config.yaml checked by its adapters (live, below).
	var live *config.Live
	cfg := func() *config.Config { return live.Get() }
	clock := core.SystemClock{}

	// What the adapters report of themselves; stored snapshots are read with
	// their schemas.
	reg := &engadapter.Registry{}
	st, err := store.Open(ctx, filepath.Join(first.Cluster.DataDir, DBFile))
	if err != nil {
		return fmt.Errorf("opening the store: %w", err)
	}
	defer st.Close()
	st.Schemas = reg.Schema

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
	llmClient := &llm.Client{Config: cfg, Key: os.Getenv(config.EnvLiteLLMKey)}
	// Each connection is opened once, with its Host: what its adapter may ask of
	// the controller. sets is made below; nothing opens a connection before.
	// The host API serves the same Hosts to adapter pods; an adapter reaches the
	// Ledger of a call it handles through calls, where its remote handle keeps it.
	var sets *k8s.AgentSets
	calls := &remote.Calls{}
	hosts := host.New(host.Deps{
		Store: st, Config: cfg, Judge: llm.Judge{Client: llmClient},
		Verifier:  &verify.Verifier{Client: kube, Namespace: ns, Config: cfg},
		AgentSets: func(cm string) (*agentfile.Set, error) { return pinnedSet(sets)(cm) },
		Alerts:    alerts.Send, Ledgers: calls.Ledger, DataDir: first.Cluster.DataDir,
	})
	tokens := host.Tokens{Dir: o.tokensDir, Connections: func() []string { return cfg().Origins() }}
	if tokens.Dir == "" {
		tokens.Dir = config.AdapterTokensDir
	}
	// Each connection's adapter is reached at cluster.adapter_url with its token,
	// the one it calls the host API with.
	client := func(name, _ string) (*remote.Client, error) {
		token, err := tokens.Token(name)
		if err != nil {
			return nil, err
		}
		return &remote.Client{URL: cfg().AdapterURL(name), Token: token, Calls: calls, Log: log}, nil
	}
	if o.local {
		local := localAdapters(cfg, hosts, calls)
		defer local.Close()
		client = local.Client
	}
	conns = &engadapter.Connections{
		Registry: reg, Client: client,
		Adapters: func() map[string]string { return cfg().Adapters() },
		Connection: func(name string) (adapter.Connection, error) {
			c := cfg()
			if err := c.Off(name); err != nil {
				return adapter.Connection{}, err
			}
			// Built-ins have no config.yaml connection; they open with their name.
			if engadapter.Builtin(name) {
				return adapter.Connection{Name: name}, nil
			}
			_, conn, ok := c.AdapterConnection(name)
			if !ok {
				return conn, fmt.Errorf("no connection %q in config.yaml", name)
			}
			conn = hosts.Connection(conn)
			if o.connection != nil {
				o.connection(&conn)
			}
			return conn, nil
		},
	}
	live = config.NewLive(ctx, first, conns, sendAlert)

	// Agent files are checked against what the adapters report: those that
	// answer now have, before the first set loads, and the engine checks them
	// again whenever an adapter reports something new.
	sets = k8s.NewAgentSets(kube, ns, first.Cluster.AgentsLabel, reg, func(cm string, err error) {
		sendAlert("config", fmt.Sprintf("agents ConfigMap %s: %v", cm, err))
	})
	conns.Discover(ctx)
	live.Refresh(ctx)
	if err := sets.Start(ctx); err != nil {
		return err
	}
	checkedGen := reg.Generation()
	recheck := func(ctx context.Context) {
		live.Refresh(ctx)
		if g := reg.Generation(); g != checkedGen {
			checkedGen = g
			sets.Recheck()
		}
	}
	launcher := &k8s.Launcher{Client: kube, Namespace: ns, Config: cfg}
	px := proxy.New(proxy.Deps{
		Store: st, Config: cfg, AgentSets: pinnedSet(sets), Clock: clock, Log: log,
		API: func(ctx context.Context, conn string) (adapter.API, error) {
			h, err := conns.Handle(ctx, conn)
			if err != nil {
				return nil, err
			}
			api, ok := adapter.As[adapter.API](h)
			if !ok {
				return nil, fmt.Errorf("connection %s takes no calls", conn)
			}
			return api, nil
		},
	})
	eng := engine.New(engine.Deps{
		Store: st, Sources: conns, Registry: reg, Recheck: recheck, Launcher: launcher, Agents: sets, Config: cfg,
		Gate:           llmClient,
		ReconcileProxy: px.Reconcile,
		Alerts:         alerts, Pings: sink, Clock: clock, Log: log,
	})
	health := http.NewServeMux()
	health.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	c := first.Cluster
	// The host API is last: it serves before the startup reconcile, since
	// adapters may call it while they settle their work.
	servers := []*http.Server{
		{Addr: port(c.HealthPort), Handler: health},
		{Addr: port(c.APIProxyPort), Handler: px},
		{Addr: port(c.SandboxAPIPort), Handler: sandbox.New(kube, ns, cfg, st, sets).Handler()},
		{Addr: port(c.HostAPIPort), Handler: remote.HostHandler(tokens.Lookup, func(conn string) adapter.Host { return hosts.For(conn) })},
	}
	hostAPI := len(servers) - 1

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
	serveOn := func(i int) {
		go func() {
			if err := servers[i].Serve(lns[i]); !errors.Is(err, http.ErrServerClosed) {
				died <- fmt.Errorf("server on %s: %w", servers[i].Addr, err)
			}
		}()
	}
	serveOn(hostAPI)
	// Settle what a crash left before api-proxy takes calls or a run starts.
	if err := eng.Start(ctx); err != nil {
		servers[hostAPI].Close()
		for _, l := range lns[:hostAPI] {
			l.Close()
		}
		return fmt.Errorf("startup reconcile: %w", err)
	}
	for i := range hostAPI {
		serveOn(i)
	}
	go func() {
		watcher.Run(ctx, config.PollInterval, func(c *config.Config) {
			live.Set(ctx, c)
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
	log.Info("controller started", "namespace", ns, "connections", slices.Sorted(maps.Keys(first.Connections)))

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
