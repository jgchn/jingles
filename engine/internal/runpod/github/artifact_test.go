package github

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/runner"
)

const (
	artHead  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	artMeta  = "/github/repos/" + testRepo + "/actions/artifacts/42"
	artZip   = artMeta + "/zip"
	artTrace = "oracle/out/scenarios/padded.trace.json"
	artData  = `{"steps":[1,2,3]}`
)

func zipOf(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, text := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, text)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func artifactJSON(head string, repoID, headRepoID int64, expired bool) string {
	var a artifact
	a.Name, a.Expired = "oracle-tier2", expired
	a.WorkflowRun.ID, a.WorkflowRun.HeadSHA = 7, head
	a.WorkflowRun.RepositoryID, a.WorkflowRun.HeadRepositoryID = repoID, headRepoID
	b, _ := json.Marshal(a)
	return string(b)
}

// artifactRun sets up a PR run with a write checkout at artHead and a proxy that
// answers the artifact's metadata with meta and its download with zipped.
func artifactRun(t *testing.T, meta, zipped string) (*fakeProxy, string) {
	t.Helper()
	p := newFakeProxy(t)
	setRunKind(t, core.KindPR)
	wt := t.TempDir()
	t.Setenv(core.EnvWorktree, wt)
	t.Setenv(runner.EnvCheckout, string(core.CheckoutWrite))
	t.Setenv(runner.EnvStartHead, artHead)
	p.respond = func(r recorded) (int, string) {
		switch r.RawPath {
		case artMeta:
			return 200, meta
		case artZip:
			return 200, zipped
		}
		return 404, `{"message":"Not Found"}`
	}
	return p, wt
}

func TestArtifactWritesOneFileIntoTheWorktree(t *testing.T) {
	zipped := zipOf(t, map[string]string{artTrace: artData, "other.json": "{}"})
	p, wt := artifactRun(t, artifactJSON(artHead, 1, 1, false), zipped)
	r := runMain(GhGetMain, "--artifact", "42", artTrace, "testdata/golden/padded.json")
	if r.code != 0 || !strings.Contains(r.stdout, "wrote testdata/golden/padded.json") || !strings.Contains(r.stdout, "oracle-tier2") {
		t.Fatalf("%+v", r)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "testdata/golden/padded.json")); err != nil || string(b) != artData {
		t.Errorf("wrote %q, %v", b, err)
	}
	sent := p.sent()
	if len(sent) != 2 || sent[0].RawPath != artMeta || sent[1].RawPath != artZip || sent[1].Auth != "Bearer run-token-value" {
		t.Errorf("sent %+v", sent)
	}
}

func TestArtifactGzipStoresItReproducibly(t *testing.T) {
	_, wt := artifactRun(t, artifactJSON(artHead, 1, 1, false), zipOf(t, map[string]string{artTrace: artData}))
	if r := runMain(GhGetMain, "--artifact", "42", artTrace, "g/padded.json.gz", "--gzip"); r.code != 0 {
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
	if string(plain) != artData || zr.Name != "" || !zr.ModTime.IsZero() {
		t.Errorf("gzip: %q, name %q, mtime %v", plain, zr.Name, zr.ModTime)
	}
	if again, _ := gzipped([]byte(artData)); !bytes.Equal(again, b) {
		t.Error("the same file gzips to different bytes")
	}
}

func TestArtifactRefusesWhatIsNotThisHeadsOrStaysOutOfTheWorktree(t *testing.T) {
	good := artifactJSON(artHead, 1, 1, false)
	zipped := zipOf(t, map[string]string{artTrace: artData})
	for _, tc := range []struct {
		name, meta string
		args       []string
		code       int
		want       string
		checkout   core.Checkout
	}{
		{name: "another head", meta: artifactJSON(sha40, 1, 1, false), args: []string{"42", artTrace, "a.json"}, code: runner.ExitUsage, want: "not this run's head"},
		{name: "a fork's run", meta: artifactJSON(artHead, 1, 2, false), args: []string{"42", artTrace, "a.json"}, code: runner.ExitUsage, want: "fork"},
		{name: "expired", meta: artifactJSON(artHead, 1, 1, true), args: []string{"42", artTrace, "a.json"}, code: runner.ExitFailed, want: "expired"},
		{name: "no such file", meta: good, args: []string{"42", "nope.json", "a.json"}, code: runner.ExitFailed, want: "has no nope.json"},
		{name: "up and out", meta: good, args: []string{"42", artTrace, "../a.json"}, code: runner.ExitUsage, want: "not a path inside the worktree"},
		{name: "absolute", meta: good, args: []string{"42", artTrace, "/tmp/a.json"}, code: runner.ExitUsage, want: "not a path inside the worktree"},
		{name: "into .git", meta: good, args: []string{"42", artTrace, ".git/hooks/pre-commit"}, code: runner.ExitUsage, want: "in .git"},
		{name: "gzip without .gz", meta: good, args: []string{"42", artTrace, "a.json", "--gzip"}, code: runner.ExitUsage, want: "ends in .gz"},
		{name: "not a number", meta: good, args: []string{"x", artTrace, "a.json"}, code: runner.ExitUsage, want: "not a number"},
		{name: "a read checkout", meta: good, args: []string{"42", artTrace, "a.json"}, code: runner.ExitUsage, want: "write checkout", checkout: core.CheckoutRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, wt := artifactRun(t, tc.meta, zipped)
			if tc.checkout != "" {
				t.Setenv(runner.EnvCheckout, string(tc.checkout))
			}
			r := runMain(GhGetMain, append([]string{"--artifact"}, tc.args...)...)
			if r.code != tc.code || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("%+v, want exit %d and %q", r, tc.code, tc.want)
			}
			if _, err := os.Stat(filepath.Join(wt, "a.json")); err == nil {
				t.Error("it wrote the file anyway")
			}
		})
	}
}

func TestArtifactDoesNotFollowALinkOutOfTheWorktree(t *testing.T) {
	_, wt := artifactRun(t, artifactJSON(artHead, 1, 1, false), zipOf(t, map[string]string{artTrace: artData}))
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(wt, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "x"), filepath.Join(wt, "link.json")); err != nil {
		t.Fatal(err)
	}
	for _, dest := range []string{"out/a.json", "link.json"} {
		if r := runMain(GhGetMain, "--artifact", "42", artTrace, dest); r.code != runner.ExitUsage {
			t.Errorf("%s: %+v", dest, r)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside the worktree: %v", entries)
	}
}

func TestArtifactPassesOnARefusal(t *testing.T) {
	p, _ := artifactRun(t, artifactJSON(artHead, 1, 1, false), "")
	p.respond = refuse(403, "actions.artifacts.read is not granted to a")
	if r := runMain(GhGetMain, "--artifact", "42", artTrace, "a.json"); r.code != runner.ExitRefused || !strings.Contains(r.stderr, "not granted") {
		t.Errorf("%+v", r)
	}
}
