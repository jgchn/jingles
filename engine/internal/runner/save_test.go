package runner

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
)

func saveMain(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := SaveMain(args, strings.NewReader(stdin), &out, &errb)
	return code, out.String(), errb.String()
}

func TestSave(t *testing.T) {
	wt := t.TempDir()
	t.Setenv(core.EnvWorktree, wt)
	t.Setenv(core.EnvCheckout, string(core.CheckoutWrite))
	if code, out, errs := saveMain(t, "data", "a/b.json"); code != 0 || !strings.Contains(out, "wrote a/b.json: 4 bytes, sha256 ") {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "a/b.json")); err != nil || string(b) != "data" {
		t.Errorf("wrote %q, %v", b, err)
	}
	if code, _, errs := saveMain(t, "data", "c.json.gz", "--gzip"); code != 0 {
		t.Fatal(errs)
	}
	b, _ := os.ReadFile(filepath.Join(wt, "c.json.gz"))
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if plain, _ := io.ReadAll(zr); string(plain) != "data" {
		t.Errorf("gzipped %q", plain)
	}
	for _, args := range [][]string{nil, {"a", "b"}, {"x.json", "--gzip"}, {"../x"}, {".git/config"}, {"--force", "x"}} {
		if code, _, _ := saveMain(t, "data", args...); code != podkit.ExitUsage {
			t.Errorf("%q: exit %d, want usage", args, code)
		}
	}
	t.Setenv(core.EnvCheckout, string(core.CheckoutRead))
	if code, _, errs := saveMain(t, "data", "d.json"); code != podkit.ExitUsage || !strings.Contains(errs, "write checkout") {
		t.Errorf("a read checkout: %d %q", code, errs)
	}
}
