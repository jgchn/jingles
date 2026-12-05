package main

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// setup writes config.yaml and a Python database with one assigner decision.
func setup(t *testing.T) (dir, cfg, python string) {
	t.Helper()
	dir = t.TempDir()
	cfg = filepath.Join(dir, "config.yaml")
	conf := "owner: jgchn\nrepos: [inference-sim/inference-sim]\nllm: { base_url: https://litellm.example }\n" +
		"images: { agent: img, sandbox: img }\ncluster: { data_dir: " + dir + " }\n"
	if err := os.WriteFile(cfg, []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile("../../internal/cutover/testdata/python-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	python = filepath.Join(dir, "python.db")
	db, err := sql.Open("sqlite", "file:"+python)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{string(schema), `INSERT INTO assignments (repo, number, head_sha, decision,
		decided_by, reason, evidence_json, decided_at) VALUES ('inference-sim/inference-sim', 5, '` +
		strings.Repeat("a", 40) + `', 'skip', 'rule', 'Not mine.', '{}', '2026-12-01T12:00:00+00:00')`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return dir, cfg, python
}

func TestRun(t *testing.T) {
	dir, cfg, python := setup(t)
	goDB := filepath.Join(dir, "jingles.db")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("[]")) }))
	defer srv.Close()
	t.Setenv("GITHUB_READ_TOKEN", "read")
	ctx := context.Background()

	var out bytes.Buffer
	if err := run(ctx, []string{"--config", cfg, "--python-db", python, "--dry-run"}, &out, srv.URL); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "would write pr-assigner state") || !strings.Contains(out.String(), "summary: 0 open PRs") {
		t.Errorf("dry run:\n%s", out.String())
	}
	if _, err := os.Stat(goDB); !os.IsNotExist(err) {
		t.Error("the dry run created the Go store")
	}

	out.Reset()
	if err := run(ctx, []string{"--config", cfg, "--python-db", python, "--github=false"}, &out, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "imported: 1 records written, 0 merged, 0 kept; 1 last heads seeded") {
		t.Errorf("import:\n%s", out.String())
	}
	// Again: the Go store tracks subjects now, so only --force imports.
	out.Reset()
	err := run(ctx, []string{"--config", cfg, "--python-db", python, "--github=false"}, &out, "")
	if err == nil || !strings.Contains(err.Error(), "already tracks 1 agent subjects") {
		t.Fatalf("second import without --force: %v", err)
	}
	if err := run(ctx, []string{"--config", cfg, "--python-db", python, "--github=false", "--force"}, &out, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "0 records written, 0 merged, 1 kept; 0 last heads seeded, 1 kept") {
		t.Errorf("second import:\n%s", out.String())
	}
}

func TestRunRefuses(t *testing.T) {
	dir, cfg, python := setup(t)
	ctx := context.Background()
	for name, args := range map[string][]string{
		"no python db":     {"--config", cfg},
		"same file":        {"--config", cfg, "--python-db", python, "--db", python},
		"missing python":   {"--config", cfg, "--python-db", filepath.Join(dir, "gone.db")},
		"report sans read": {"--config", cfg, "--python-db", python, "--dry-run"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GITHUB_READ_TOKEN", "")
			if err := run(ctx, args, &bytes.Buffer{}, ""); err == nil {
				t.Error("want an error")
			}
		})
	}
	if _, err := os.Stat(filepath.Join(dir, "gone.db")); !os.IsNotExist(err) {
		t.Error("a missing Python database was created")
	}
}

// A paused Python controller is refused unless --force, and a dry run only notes it.
func TestRunRefusesAPausedController(t *testing.T) {
	_, cfg, python := setup(t)
	db, err := sql.Open("sqlite", "file:"+python)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO kv (key, value) VALUES ('paused', '1')"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	ctx := context.Background()
	args := []string{"--config", cfg, "--python-db", python, "--github=false"}
	if err := run(ctx, args, &bytes.Buffer{}, ""); err == nil || !strings.Contains(err.Error(), "was paused") {
		t.Errorf("err = %v, want the pause refused", err)
	}
	var out bytes.Buffer
	if err := run(ctx, append(args, "--dry-run"), &out, ""); err != nil || !strings.Contains(out.String(), "note: the Python controller was paused") {
		t.Errorf("dry run: %v\n%s", err, out.String())
	}
	if err := run(ctx, append(args, "--force"), &bytes.Buffer{}, ""); err != nil {
		t.Errorf("with --force: %v", err)
	}
}
