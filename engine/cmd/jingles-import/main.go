// Command jingles-import runs once at cutover, after the Python controller has
// stopped and before the Go controller first starts (engine/deploy/README.md). It
// imports the assigner's and CI approver's decisions from the Python database
// into the Go store's script state, seeds those agents' last heads, and reports
// what the engine will rebuild from markers on GitHub at first sight. It refuses
// a Go store that already tracks subjects, since it never replaces what is there,
// and a paused Python controller, unless --force.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/cutover"
	"github.com/jgchn/jingles/engine/internal/github"
	"github.com/jgchn/jingles/engine/internal/store"
)

// dbFile is the Go store under cluster.data_dir, as jingles-controller opens it.
const dbFile = "jingles.db"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, ""); err != nil {
		fmt.Fprintln(os.Stderr, "jingles-import:", err)
		os.Exit(1)
	}
}

// run is main with its arguments; githubURL "" means api.github.com.
func run(ctx context.Context, args []string, out io.Writer, githubURL string) error {
	fs := flag.NewFlagSet("jingles-import", flag.ContinueOnError)
	fs.SetOutput(out)
	configPath := fs.String("config", "", "config.yaml (default $JINGLES_CONFIG, else "+config.DefaultConfigPath+")")
	pythonDB := fs.String("python-db", "", "the Python controller's jingles.db (required)")
	goDB := fs.String("db", "", "the Go store (default <cluster.data_dir>/"+dbFile+")")
	dryRun := fs.Bool("dry-run", false, "print what would be written; open no Go store")
	report := fs.Bool("github", true, "report the marked reviews the engine reads at first sight (GITHUB_READ_TOKEN)")
	force := fs.Bool("force", false, "import into a Go store that already tracks subjects, keeping what it holds, or from a paused Python controller")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pythonDB == "" || fs.NArg() > 0 {
		return errors.New("usage: jingles-import --python-db PATH [--config PATH] [--db PATH] [--dry-run] [--github=false] [--force]")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if *goDB == "" {
		*goDB = filepath.Join(cfg.Cluster.DataDir, dbFile)
	}
	if same, err := sameFile(*pythonDB, *goDB); err != nil {
		return err
	} else if same {
		return fmt.Errorf("the Go store %s must not be the Python database", *goDB)
	}
	if _, err := os.Stat(*pythonDB); err != nil {
		return err // a missing file would otherwise be created empty, read-only or not
	}

	plan, err := cutover.ReadPython(ctx, *pythonDB, cfg.CIApprover.Mode == "auto")
	if err != nil {
		return err
	}
	if !*dryRun && !*force {
		if plan.Paused {
			return errors.New("the Python controller was paused, and the Go controller starts unpaused; unpause it first, or pass --force")
		}
		if n, err := cutover.GoSubjects(ctx, *goDB); err != nil {
			return fmt.Errorf("reading the Go store: %w", err)
		} else if n > 0 {
			return fmt.Errorf("the Go store %s already tracks %d agent subjects, which the import would keep over "+
				"Python's state; start from an empty jingles-engine-data, or pass --force", *goDB, n)
		}
	}
	for _, n := range plan.Notes {
		fmt.Fprintln(out, "note:", n)
	}
	if *dryRun {
		cutover.Print(plan, out)
		fmt.Fprintf(out, "dry run: %d records and %d seeds to write where absent\n", len(plan.Records), len(plan.Seeds))
	} else {
		st, err := store.Open(ctx, *goDB)
		if err != nil {
			return fmt.Errorf("opening the Go store: %w", err)
		}
		res, err := cutover.Apply(ctx, st, plan, time.Now().UTC(), out)
		st.Close()
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "imported: %d records written, %d merged, %d kept; %d last heads seeded, %d kept\n",
			res.Written, res.Merged, res.Kept, res.Seeded, res.SeedsKept)
	}

	if !*report {
		return nil
	}
	tokens := github.TokensFromEnv()
	if tokens.Read == "" {
		return errors.New("the GitHub report needs " + config.EnvGitHubRead + "; pass --github=false to skip it")
	}
	gh, err := github.New(github.Options{Owner: cfg.Owner, Tokens: github.Tokens{Read: tokens.Read}, BaseURL: githubURL})
	if err != nil {
		return err
	}
	return cutover.Report(ctx, gh, cfg.Repos, out)
}

// sameFile reports whether a and b are one file; a missing b is not a.
func sameFile(a, b string) (bool, error) {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true, nil
	}
	fb, err := os.Stat(b)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	fa, err := os.Stat(a)
	if err != nil {
		return false, nil // reported when the Python database is opened
	}
	return os.SameFile(fa, fb), nil
}
