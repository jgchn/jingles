// Command configure renders deploy/jingles.env into the kustomize overlays under
// deploy/generated/: the deploy (engine/deploy/base, the engine's own manifests,
// with deploy/settings.yaml), its adapter pods (adapters/, which also applies
// alone), and its verify Jobs. It finds the adapters in adapters/
// (each a module whose root package is main), builds each, and checks
// config.yaml and the agent files with them as the controller will, each run
// as its own process as its pod runs it. Each adapter's deploy.yaml says what
// jingles.env holds for it. It runs client-side only: it never contacts the
// cluster, applies nothing, and never prints a secret. Run it from the repo
// root (make engine-deploy-config).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/check"
)

// maxAgentsBytes keeps the agents ConfigMap under Kubernetes' 1 MiB object limit,
// with room for its metadata.
const maxAgentsBytes = 900 << 10

func main() {
	envDefault := os.Getenv("JINGLES_ENV")
	if envDefault == "" {
		envDefault = "deploy/jingles.env"
	}
	o := options{}
	flag.StringVar(&o.env, "env", envDefault, "the deploy values (default $JINGLES_ENV, else deploy/jingles.env)")
	flag.StringVar(&o.deploy, "deploy", "engine/deploy", "the engine's manifests, with base/ and verify/")
	flag.StringVar(&o.settings, "settings", "deploy/settings.yaml", "the settings nothing per install changes")
	flag.StringVar(&o.agents, "agents", "config/agents", "the agent files, with grants/ in it")
	flag.StringVar(&o.out, "out", "deploy/generated", "where the overlays go; emptied first")
	flag.StringVar(&o.repo, "repo", ".", "the repo root, with adapters/ and adapterkit/")
	flag.StringVar(&o.tokens, "tokens-key", "", "the key adapter tokens come from; made if missing (default adapter-tokens.key beside -env)")
	flag.Parse()
	if err := movedFrom("engine/deploy", o.env, envDefault); err != nil {
		fmt.Fprintln(os.Stderr, "configure:", err)
		os.Exit(1)
	}
	if err := configure(o, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "configure:", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "Rendered %s (secrets under secrets/, gitignored). Review it with:\n"+
		"  kubectl kustomize %[1]s | less\nthen apply it yourself (deploy/README.md).\n", o.out)
}

type options struct {
	env, deploy, settings, agents, out, repo, tokens string
	// built are adapters already found and built (tests); nil finds and
	// builds repo's.
	built []*adapterDir
}

func configure(o options, log io.Writer) error {
	text, err := os.ReadFile(o.env)
	if err != nil {
		return fmt.Errorf("%w; copy deploy/jingles.env.example to it and fill it in", err)
	}
	ads := o.built
	if ads == nil {
		if ads, err = findAdapters(o.repo); err != nil {
			return err
		}
	}
	env, notes, err := parseEnv(string(text), ads)
	if err != nil {
		return fmt.Errorf("%s: %w", o.env, err)
	}
	for _, n := range notes {
		fmt.Fprintln(log, "configure:", n)
	}
	v, err := checkEnv(env, ads)
	if err != nil {
		return fmt.Errorf("%s: %w", o.env, err)
	}
	ctx := context.Background()
	bin, err := os.MkdirTemp("", "jingles-configure-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(bin)
	if o.built == nil {
		if err := buildAdapters(ctx, o.repo, bin, ads); err != nil {
			return err
		}
	}

	settings, err := os.ReadFile(o.settings)
	if err != nil {
		return err
	}
	grants, err := readGrants(filepath.Join(o.agents, "grants"))
	if err != nil {
		return err
	}
	configYAML, cfg, offFor, err := buildConfig(settings, grants, v)
	if err != nil {
		return err
	}
	procs := &servers{ads: ads, dir: bin}
	defer procs.Close()
	cfg, reg, err := check.Connections(ctx, cfg, procs.Client)
	if err != nil {
		return err
	}
	set, err := check.LoadAgents(o.agents, reg)
	if err != nil {
		return fmt.Errorf("%s: %w", o.agents, err)
	}
	if err := checkAgents(set, cfg, offFor, log); err != nil {
		return err
	}
	if o.tokens == "" {
		o.tokens = filepath.Join(filepath.Dir(o.env), "adapter-tokens.key")
	}
	key, err := tokenKey(o.tokens, log)
	if err != nil {
		return err
	}
	return render(o.out, o.deploy, o.repo, v, cfg, configYAML, set.Files, sourceCommit(o.agents, log), key)
}

// movedFrom refuses to render when the default env is missing but old, where
// jingles.env and its token key lived before they moved to deploy/, has one:
// rendering without that key would make every adapter token anew.
func movedFrom(old, env, envDefault string) error {
	if env != envDefault || envDefault != "deploy/jingles.env" {
		return nil
	}
	if _, err := os.Stat(env); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if _, err := os.Stat(filepath.Join(old, "jingles.env")); err != nil {
		return nil
	}
	return fmt.Errorf("jingles.env moved to deploy/: mv %[1]s/jingles.env %[1]s/adapter-tokens.key deploy/ and rm -r %[1]s/generated", old)
}

// readGrants reads every *.yaml in dir, by file name.
func readGrants(dir string) (map[string][]byte, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no grants in %s: without one, no agent runs", dir)
	}
	out := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		out[filepath.Base(p)] = b
	}
	return out, nil
}

// checkAgents fails on what would disable an agent on the cluster, and notes the
// agents that will not run for want of a grant.
func checkAgents(set *check.AgentSet, cfg *check.Config, offFor map[string][]string, log io.Writer) error {
	var errs []error
	for _, p := range set.Problems {
		errs = append(errs, p)
	}
	size := 0
	for _, text := range set.Files {
		size += len(text)
	}
	if size > maxAgentsBytes {
		errs = append(errs, fmt.Errorf("config/agents/ holds %d bytes; a ConfigMap takes about %d", size, maxAgentsBytes))
	}
	for _, name := range slices.Sorted(maps.Keys(set.Agents)) {
		a := set.Agents[name]
		if a.Image != "" && cfg.Images[a.Image] == "" {
			errs = append(errs, fmt.Errorf("%s: image %q is not a key of images", a.File, a.Image))
		}
		var conn, adp string
		var kind core.SubjectKind
		if a.Source != nil {
			// A built-in source needs no grant entry: every grant entry is off the
			// subject's connection.
			conn, adp, kind = a.Source.Conn(), a.Source.Adapter, a.Source.Kind
		}
		if cfg.Agents[name] == nil {
			fmt.Fprintf(log, "configure: %s has no grant, so it stays off\n", name)
			if keys := offFor[name]; len(keys) > 0 {
				fmt.Fprintf(log, "configure: set %s in jingles.env to turn %s on\n", joinNames(keys), name)
			}
			continue
		}
		if err := cfg.CheckAgent(name, conn, adp, kind); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.File, err))
		}
		// End actions are granted on the source's own connection.
		g := cfg.Grant(name, conn)
		if err := a.CheckGrant(func(act string) bool { return g != nil && g.ActEntry(act) != nil }); err != nil {
			errs = append(errs, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Agents)) {
		if set.Agents[name] == nil {
			fmt.Fprintf(log, "configure: a grant names %s, which no agent file defines\n", name)
		}
	}
	return errors.Join(errs...)
}

// sourceCommit is the commit the agent files come from, with -dirty when they
// differ from it, for the agents ConfigMap's annotation.
func sourceCommit(dir string, log io.Writer) string {
	head, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		fmt.Fprintln(log, "configure: not a git checkout; the agents ConfigMap's source commit is unknown")
		return "unknown"
	}
	commit := strings.TrimSpace(string(head))
	status, err := exec.Command("git", "-C", dir, "status", "--porcelain", "--", ".").Output()
	if err != nil || len(status) > 0 {
		commit += "-dirty"
	}
	return commit
}
