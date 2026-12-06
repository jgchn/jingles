package github

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/runner"
)

const (
	saveData = `{"steps":[1,2,3]}`
	savePath = "/artifact-file?artifact=42&file=out/padded.json"
)

// saveRun sets up a run with a write checkout and a proxy that answers saveData.
func saveRun(t *testing.T) (*fakeProxy, string) {
	t.Helper()
	p := newFakeProxy(t)
	p.respond = func(recorded) (int, string) { return 200, saveData }
	wt := t.TempDir()
	t.Setenv(core.EnvWorktree, wt)
	t.Setenv(runner.EnvCheckout, string(core.CheckoutWrite))
	return p, wt
}

func TestOutputSavesTheAnswerIntoTheWorktree(t *testing.T) {
	p, wt := saveRun(t)
	r := runMain(ghMain, "api", "GET", savePath, "--output", "testdata/golden/padded.json")
	if r.code != 0 || !strings.Contains(r.stdout, "wrote testdata/golden/padded.json: 17 bytes, sha256 ") || strings.Contains(r.stdout, saveData) {
		t.Fatalf("%+v", r)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "testdata/golden/padded.json")); err != nil || string(b) != saveData {
		t.Errorf("wrote %q, %v", b, err)
	}
	if sent := p.sent(); len(sent) != 1 || sent[0].RawPath != "/github"+savePath {
		t.Errorf("sent %+v", sent)
	}
}

func TestOutputGzipStoresItReproducibly(t *testing.T) {
	_, wt := saveRun(t)
	if r := runMain(ghMain, "api", "GET", savePath, "--output", "g/padded.json.gz", "--gzip"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	b, err := os.ReadFile(filepath.Join(wt, "g/padded.json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if string(plain) != saveData || zr.Name != "" || !zr.ModTime.IsZero() {
		t.Errorf("gzip: %q, name %q, mtime %v", plain, zr.Name, zr.ModTime)
	}
	if again, _ := gzipped([]byte(saveData)); !bytes.Equal(again, b) {
		t.Error("the same answer gzips to different bytes")
	}
}

func TestOutputStaysInTheWorktree(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		want     string
		checkout core.Checkout
	}{
		{name: "up and out", args: []string{"--output", "../a.json"}, want: "not a path inside the worktree"},
		{name: "absolute", args: []string{"--output", "/tmp/a.json"}, want: "not a path inside the worktree"},
		{name: "into .git", args: []string{"--output", ".git/hooks/pre-commit"}, want: "in .git"},
		{name: "gzip without .gz", args: []string{"--output", "a.json", "--gzip"}, want: "ends in .gz"},
		{name: "gzip alone", args: []string{"--gzip"}, want: "goes with --output"},
		{name: "a read checkout", args: []string{"--output", "a.json"}, want: "write checkout", checkout: core.CheckoutRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, wt := saveRun(t)
			if tc.checkout != "" {
				t.Setenv(runner.EnvCheckout, string(tc.checkout))
			}
			r := runMain(ghMain, append([]string{"api", "GET", savePath}, tc.args...)...)
			if r.code != runner.ExitUsage || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("%+v, want %q", r, tc.want)
			}
			if len(p.sent()) != 0 {
				t.Error("it called the proxy anyway")
			}
			if _, err := os.Stat(filepath.Join(wt, "a.json")); err == nil {
				t.Error("it wrote the file anyway")
			}
		})
	}
	if _, err := ParseGhArgs([]string{"api", "POST", savePath, "--output", "a.json"}, strings.NewReader("")); err == nil {
		t.Error("--output on a POST parsed")
	}
}

func TestOutputDoesNotFollowALinkOutOfTheWorktree(t *testing.T) {
	_, wt := saveRun(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(wt, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "x"), filepath.Join(wt, "link.json")); err != nil {
		t.Fatal(err)
	}
	for _, dest := range []string{"out/a.json", "link.json"} {
		if r := runMain(ghMain, "api", "GET", savePath, "--output", dest); r.code != runner.ExitUsage {
			t.Errorf("%s: %+v", dest, r)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside the worktree: %v", entries)
	}
}

func TestOutputWritesNothingOnARefusal(t *testing.T) {
	p, wt := saveRun(t)
	p.respond = refuse(403, "artifact 42 is from a fork's run")
	if r := runMain(ghMain, "api", "GET", savePath, "--output", "a.json"); r.code != runner.ExitRefused || !strings.Contains(r.stderr, "fork's run") {
		t.Errorf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(wt, "a.json")); err == nil {
		t.Error("it wrote the refusal")
	}
}
