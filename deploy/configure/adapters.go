package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapterkit/serve"
)

// An adapter is a module of its own in adapters/<name> whose root package is
// its process. configure finds them there, so a new one needs no change here.
type adapterDir struct {
	name   string
	deploy *deployDecl // adapters/<name>/deploy.yaml; empty when there is none
	info   rpc.Info    // what -self-check reported; zero until built
	bin    string
}

// findAdapters are the adapters in repo/adapters, by name: each directory
// with a go.mod and a main package at its root, with its deploy.yaml.
func findAdapters(repo string) ([]*adapterDir, error) {
	dirs, err := filepath.Glob(filepath.Join(repo, "adapters", "*", "go.mod"))
	if err != nil {
		return nil, err
	}
	var out []*adapterDir
	for _, mod := range dirs {
		dir := filepath.Dir(mod)
		if ok, err := isMain(dir); err != nil || !ok {
			if err != nil {
				return nil, err
			}
			continue
		}
		d, err := readDeploy(filepath.Join(dir, deployFile))
		if err != nil {
			return nil, err
		}
		out = append(out, &adapterDir{name: filepath.Base(dir), deploy: d})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no adapters in %s", filepath.Join(repo, "adapters"))
	}
	return out, nil
}

// isMain reports whether dir's package, its non-test Go files, is main.
func isMain(dir string) (bool, error) {
	files, _, err := packageFiles(dir)
	if err != nil {
		return false, nil // no Go package at the root
	}
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, files[0]), nil, parser.PackageClauseOnly)
	if err != nil {
		return false, err
	}
	return f.Name.Name == "main", nil
}

// buildAdapters builds each adapter into bin, as its pod's supervisor does
// (its own module, GOWORK=off), and runs it with -self-check for its Info.
// Go's build cache makes a build of unchanged source only a link.
func buildAdapters(ctx context.Context, repo, bin string, ads []*adapterDir) error {
	errs := make([]error, len(ads))
	var wg sync.WaitGroup
	for i, a := range ads {
		wg.Go(func() { errs[i] = a.build(ctx, repo, bin) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (a *adapterDir) build(ctx context.Context, repo, bin string) error {
	a.bin = filepath.Join(bin, a.name)
	cmd := exec.CommandContext(ctx, "go", "build", "-o", a.bin, ".")
	cmd.Dir = filepath.Join(repo, "adapters", a.name)
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("adapter %s does not build: %w\n%s", a.name, err, out)
	}
	var stdout, stderr bytes.Buffer
	cmd = exec.CommandContext(ctx, a.bin, "-self-check")
	cmd.Env, cmd.Stdout, cmd.Stderr = adapterEnv(), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("adapter %s fails its self-check: %w\n%s", a.name, err, stderr.Bytes())
	}
	if err := json.Unmarshal(stdout.Bytes(), &a.info); err != nil {
		return fmt.Errorf("adapter %s: its self-check: %w", a.name, err)
	}
	if a.info.Name != a.name {
		return fmt.Errorf("adapters/%s reports the name %q; an adapter's directory is its name", a.name, a.info.Name)
	}
	return nil
}

// adapterEnv is what an adapter process here inherits: enough to run, none of
// the caller's credentials.
func adapterEnv() []string {
	var env []string
	for _, k := range []string{"PATH", "HOME", "TMPDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// infos are ads' Infos, with no funcs.
func infos(ads []*adapterDir) []adapter.Info {
	out := make([]adapter.Info, len(ads))
	for i, a := range ads {
		out[i] = a.info.Adapter()
	}
	return out
}

// info is adapter name's Info.
func info(ads []*adapterDir, name string) (rpc.Info, bool) {
	i := slices.IndexFunc(ads, func(a *adapterDir) bool { return a.name == name })
	if i < 0 {
		return rpc.Info{}, false
	}
	return ads[i].info, true
}

// toolPackages are the packages of adapter name's run-pod tools.
func toolPackages(ads []*adapterDir, name string) []string {
	inf, _ := info(ads, name)
	var pkgs []string
	for _, t := range inf.Tools {
		pkgs = append(pkgs, t.Package)
	}
	return pkgs
}

// servers runs each connection's adapter as its own process serving only that
// connection, as its pod runs it, with no Secrets and no host: what checking
// config.yaml needs. It is safe for concurrent use.
type servers struct {
	ads []*adapterDir
	dir string // token files

	mu    sync.Mutex
	procs map[string]*server
}

type server struct {
	adapter string
	cmd     *exec.Cmd
	client  *remote.Client
}

// readyWait is how long an adapter process has to answer /v1/info.
const readyWait = 30 * time.Second

// Client is the client of connection conn's adapter adp, started on first
// use.
func (s *servers) Client(conn, adp string) (*remote.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.procs[conn]; p != nil && p.adapter == adp {
		return p.client, nil
	}
	i := slices.IndexFunc(s.ads, func(a *adapterDir) bool { return a.name == adp })
	if i < 0 {
		return nil, fmt.Errorf("adapter %s is not in adapters/", adp)
	}
	token := adapterToken([]byte("configure"), conn)
	tokenFile := filepath.Join(s.dir, conn+".token")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := ln.Addr().String()
	ln.Close()
	var logs bytes.Buffer
	cmd := exec.Command(s.ads[i].bin)
	cmd.Env = append(adapterEnv(), serve.EnvAddr+"="+addr, serve.EnvConnection+"="+conn, serve.EnvTokenFile+"="+tokenFile)
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	c := &remote.Client{URL: "http://" + addr, Token: token, Calls: &remote.Calls{}}
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := c.Info(ctx)
		cancel()
		if err == nil {
			break
		}
		select {
		case werr := <-exited:
			return nil, fmt.Errorf("connection %s: adapter %s exited: %v\n%s", conn, adp, werr, logs.Bytes())
		default:
		}
		if time.Since(start) > readyWait {
			cmd.Process.Kill()
			return nil, fmt.Errorf("connection %s: adapter %s did not answer in %s: %w", conn, adp, readyWait, err)
		}
	}
	if s.procs == nil {
		s.procs = map[string]*server{}
	}
	if old := s.procs[conn]; old != nil {
		old.cmd.Process.Kill()
	}
	s.procs[conn] = &server{adapter: adp, cmd: cmd, client: c}
	return c, nil
}

// Close stops every adapter process.
func (s *servers) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range slices.Sorted(maps.Keys(s.procs)) {
		s.procs[conn].cmd.Process.Kill()
	}
	s.procs = nil
}

// joinNames is names as "a, b, and c" for messages.
func joinNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	}
	return strings.Join(names[:len(names)-1], ", ") + ", and " + names[len(names)-1]
}
