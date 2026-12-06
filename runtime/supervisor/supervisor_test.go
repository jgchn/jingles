package supervisor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/rpc"
)

type entry struct {
	name, body string
	typ        byte
	link       string
}

func tgz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Typeflag: typ, Linkname: e.link, Mode: 0o600, ModTime: time.Now()}
		if typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUnpack(t *testing.T) {
	a := tgz(t, entry{name: "adapters/fake/", typ: tar.TypeDir}, entry{name: "adapters/fake/go.mod", body: "module x\n"}, entry{name: "adapterkit/a.go", body: "package a\n"})
	b := tgz(t, entry{name: "adapterkit/a.go", body: "package a\n"}, entry{name: "adapters/fake/go.mod", body: "module x\n"})
	c := tgz(t, entry{name: "adapterkit/a.go", body: "package b\n"}, entry{name: "adapters/fake/go.mod", body: "module x\n"})
	ha, err := Unpack(bytes.NewReader(a), filepath.Join(t.TempDir(), "src"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "src")
	hb, err := Unpack(bytes.NewReader(b), dir)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := Unpack(bytes.NewReader(c), filepath.Join(t.TempDir(), "src"))
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Errorf("the same files packed differently hash differently: %s, %s", ha, hb)
	}
	if ha == hc {
		t.Error("different content hashes the same")
	}
	got, err := os.ReadFile(filepath.Join(dir, "adapterkit", "a.go"))
	if err != nil || string(got) != "package a\n" {
		t.Errorf("a.go = %q, %v", got, err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "adapterkit", "a.go")); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, want 0644", fi.Mode().Perm())
	}
}

func TestUnpackRefuses(t *testing.T) {
	big := make([]byte, maxArchive+1)
	_, _ = rand.Read(big)
	cases := map[string][]byte{
		"absolute":       tgz(t, entry{name: "/etc/passwd", body: "x"}),
		"dot dot":        tgz(t, entry{name: "../x", body: "x"}),
		"inner dot dot":  tgz(t, entry{name: "a/../../x", body: "x"}),
		"unclean":        tgz(t, entry{name: "a/./x", body: "x"}),
		"symlink":        tgz(t, entry{name: "a", typ: tar.TypeSymlink, link: "/etc"}),
		"hard link":      tgz(t, entry{name: "a", typ: tar.TypeLink, link: "b"}),
		"device":         tgz(t, entry{name: "a", typ: tar.TypeChar}),
		"listed twice":   tgz(t, entry{name: "a", body: "x"}, entry{name: "a", body: "y"}),
		"file too large": tgz(t, entry{name: "a", body: strings.Repeat("x", maxFile+1)}),
		"archive large":  big,
		"not gzip":       []byte("plain text"),
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			if _, err := Unpack(bytes.NewReader(b), filepath.Join(parent, "src")); err == nil {
				t.Fatal("unpacked")
			}
			if _, err := os.Lstat(filepath.Join(parent, "x")); err == nil {
				t.Error("wrote outside dir")
			}
		})
	}
}

// fakeAdapter is the source of a stdlib-only adapter that reports info on
// -self-check, serves /v1/info with the connection's token, and exits 7 on
// SIGTERM. extra are more fields of its info, each led by a comma.
func fakeAdapter(name string, version int, caps string, extra ...string) []entry {
	info := fmt.Sprintf(`{"name":%q,"interface_version":%d,"capabilities":[%s]%s}`, name, version, caps, strings.Join(extra, ""))
	main := fmt.Sprintf(`package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

const info = %q

func main() {
	self := flag.Bool("self-check", false, "")
	flag.Parse()
	if *self {
		fmt.Println(info)
		return
	}
	token, _ := os.ReadFile(os.Getenv("JINGLES_ADAPTER_TOKEN_FILE"))
	http.HandleFunc("/v1/info", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+strings.TrimSpace(string(token)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, info)
	})
	go http.ListenAndServe(os.Getenv("JINGLES_ADAPTER_ADDR"), nil)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM)
	<-ch
	os.Exit(7)
}
`, info)
	return []entry{
		{name: "adapters/" + name + "/go.mod", body: "module example.com/fake\n\ngo 1.27\n"},
		{name: "adapters/" + name + "/main.go", body: main},
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// newConfig is a supervisor for source, with the user's Go build cache (so
// the standard library is compiled already) and its own binary cache.
func newConfig(t *testing.T, source []byte) *Config {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "source.tar.gz")
	if err := os.WriteFile(src, source, 0o644); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	t.Setenv("JINGLES_ADAPTER_ADDR", addr)
	t.Setenv("JINGLES_ADAPTER_TOKEN_FILE", token)
	return &Config{
		Adapter: "fake", Source: src, WorkDir: filepath.Join(dir, "work"), CacheDir: filepath.Join(dir, "cache"),
		GoCache: goEnv(t, "GOCACHE"), GoModCache: filepath.Join(dir, "gomod"),
		HealthAddr: freeAddr(t), AdapterAddr: addr, TokenFile: token, Connection: "conn",
		Log: slog.New(slog.NewTextHandler(os.Stderr, nil)), AlertRetry: 10 * time.Millisecond,
		cgroupMemoryMax: filepath.Join(dir, "memory.max"),
	}
}

func goEnv(t *testing.T, key string) string {
	t.Helper()
	out, err := exec.Command("go", "env", key).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func binaries(t *testing.T, c *Config) []string {
	t.Helper()
	var names []string
	entries, _ := os.ReadDir(filepath.Join(c.CacheDir, "bin"))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestBuildCache(t *testing.T) {
	c := newConfig(t, nil)
	ctx := context.Background()
	unpack := func(entries []entry) string {
		_ = os.RemoveAll(c.WorkDir)
		_ = os.MkdirAll(c.WorkDir, 0o755)
		h, err := Unpack(bytes.NewReader(tgz(t, entries...)), c.srcDir())
		if err != nil {
			t.Fatal(err)
		}
		return cacheKey(h)
	}
	key := unpack(fakeAdapter("fake", rpc.InterfaceVersion, `"api"`))
	bin, cached, err := c.build(ctx, key)
	if err != nil || cached {
		t.Fatalf("first build: cached %v, %v", cached, err)
	}
	if again, cached, err := c.build(ctx, unpack(fakeAdapter("fake", rpc.InterfaceVersion, `"api"`))); err != nil || !cached || again != bin {
		t.Fatalf("same source: %s cached %v, %v", again, cached, err)
	}
	if other, cached, err := c.build(ctx, unpack(fakeAdapter("fake", rpc.InterfaceVersion, `"source"`))); err != nil || cached || other == bin {
		t.Fatalf("changed source: %s cached %v, %v", other, cached, err)
	}
	if got := binaries(t, c); len(got) != 2 {
		t.Errorf("cache holds %v, want two binaries", got)
	}
}

func TestBuildConcurrent(t *testing.T) {
	c := newConfig(t, nil)
	_ = os.MkdirAll(c.WorkDir, 0o755)
	h, err := Unpack(bytes.NewReader(tgz(t, fakeAdapter("fake", rpc.InterfaceVersion, `"api"`)...)), c.srcDir())
	if err != nil {
		t.Fatal(err)
	}
	key := cacheKey(h)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() {
			// Each its own copy of the config, as each pod is.
			c := *c
			bin, _, err := c.build(context.Background(), key)
			if err == nil {
				_, err = c.selfCheck(context.Background(), bin)
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("build %d: %v", i, err)
		}
	}
	if got := binaries(t, c); len(got) != 1 {
		t.Errorf("cache holds %v, want one binary and no temporary files", got)
	}
}

func TestSelfCheck(t *testing.T) {
	cases := []struct {
		name    string
		adapter string
		version int
		caps    string
		want    string // in the error; empty means accepted
	}{
		{"accepted", "fake", rpc.InterfaceVersion, `"api"`, ""},
		{"interface version", "fake", rpc.InterfaceVersion + 1, `"api"`, fmt.Sprintf("interface version %d, this runtime runs %d", rpc.InterfaceVersion+1, rpc.InterfaceVersion)},
		{"bad schema", "fake", rpc.InterfaceVersion, `"bogus"`, `unknown capability "bogus"`},
		{"other adapter", "other", rpc.InterfaceVersion, `"api"`, `reports adapter "other"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := fakeAdapter(tc.adapter, tc.version, tc.caps)
			for i := range files {
				files[i].name = strings.Replace(files[i].name, "adapters/"+tc.adapter, "adapters/fake", 1)
			}
			c := newConfig(t, tgz(t, files...))
			_, err := c.prepare(context.Background())
			if tc.want == "" && err != nil {
				t.Fatal(err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// toolAdapter is fakeAdapter shipping one tool, fake-tool, which prints say.
func toolAdapter(say string) []entry {
	files := fakeAdapter("fake", rpc.InterfaceVersion, `"api"`, `,"tools":[{"name":"fake-tool","package":"./cmd/fake-tool"}]`)
	return append(files, entry{name: "adapters/fake/cmd/fake-tool/main.go",
		body: "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Print(" + strconv.Quote(say) + ") }\n"})
}

func TestTools(t *testing.T) {
	c := newConfig(t, nil)
	c.ToolsRetain = time.Hour
	root := filepath.Join(c.CacheDir, "tools")
	prepare := func(say string) string {
		t.Helper()
		if err := os.WriteFile(c.Source, tgz(t, toolAdapter(say)...), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := c.prepare(context.Background()); err != nil {
			t.Fatal(err)
		}
		key, err := os.Readlink(filepath.Join(root, "current"))
		if err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(filepath.Join(root, "current", "fake-tool")).Output()
		if err != nil || string(out) != say {
			t.Fatalf("fake-tool printed %q, %v; want %q", out, err, say)
		}
		if fi, err := os.Stat(filepath.Join(root, key)); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("tools dir: %v, %v", fi, err)
		}
		return key
	}
	dirs := func() []string {
		var out []string
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if e.IsDir() {
				out = append(out, e.Name())
			}
		}
		return out
	}
	k1 := prepare("one")
	if again := prepare("one"); again != k1 {
		t.Errorf("the same source moved current to %s", again)
	}
	k2 := prepare("two")
	if k2 == k1 || !slices.Equal(dirs(), slices.Sorted(slices.Values([]string{k1, k2}))) {
		t.Errorf("after a change: dirs %v, want %s and %s", dirs(), k1, k2)
	}
	// A run that pinned k1 may still be running two swaps later.
	k3 := prepare("three")
	if got := dirs(); !slices.Equal(got, slices.Sorted(slices.Values([]string{k1, k2, k3}))) {
		t.Errorf("after two quick changes: dirs %v, want all of %s, %s, and %s", got, k1, k2, k3)
	}
	// Past the retention since it stopped being current, k1 goes; k2 stopped
	// only at the last swap, so it stays.
	old := time.Now().Add(-2 * c.ToolsRetain)
	if err := os.Chtimes(filepath.Join(root, k1), old, old); err != nil {
		t.Fatal(err)
	}
	k4 := prepare("four")
	if got := dirs(); !slices.Equal(got, slices.Sorted(slices.Values([]string{k2, k3, k4}))) {
		t.Errorf("after k1's retention: dirs %v, want %s, %s, and %s", got, k2, k3, k4)
	}
}

func TestToolsRetainFromEnv(t *testing.T) {
	t.Setenv(EnvAdapter, "fake")
	t.Setenv(EnvCache, t.TempDir())
	if c, err := FromEnv(); err != nil || c.ToolsRetain != DefaultToolsRetain {
		t.Fatalf("unset: %v, %v", c.ToolsRetain, err)
	}
	t.Setenv(EnvToolsRetain, "75m")
	if c, err := FromEnv(); err != nil || c.ToolsRetain != 75*time.Minute {
		t.Fatalf("75m: %v, %v", c.ToolsRetain, err)
	}
	t.Setenv(EnvToolsRetain, "soon")
	if _, err := FromEnv(); err == nil {
		t.Fatal("a bad duration was accepted")
	}
}

func TestToolBuildFails(t *testing.T) {
	files := toolAdapter("x")
	files[len(files)-1].body = "package main\n\nfunc main() { nope() }\n"
	c := newConfig(t, tgz(t, files...))
	if _, err := c.prepare(context.Background()); err == nil || !strings.Contains(err.Error(), "tool fake-tool") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(c.CacheDir, "tools", "current")); err == nil {
		t.Error("a failed tool build moved current")
	}
}

func TestGoEnv(t *testing.T) {
	c := newConfig(t, nil)
	if err := os.WriteFile(c.cgroupMemoryMax, []byte("4000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOMAXPROCS", "2")
	t.Setenv("GOFLAGS", "-mod=mod")
	env := c.goEnv()
	for _, want := range []string{"GOMEMLIMIT=1500", "GOMAXPROCS=2", "GOFLAGS=-trimpath", "GOWORK=off", "GOMODCACHE=" + c.GoModCache} {
		if !slices.Contains(env, want) {
			t.Errorf("env lacks %s", want)
		}
	}
	if slices.Contains(env, "GOFLAGS=-mod=mod") {
		t.Error("env keeps the pod's GOFLAGS")
	}
	if err := os.WriteFile(c.cgroupMemoryMax, []byte("max\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if env := c.goEnv(); slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "GOMEMLIMIT=") }) {
		t.Error("GOMEMLIMIT set with no memory limit")
	}
}

func get(url string) int {
	resp, err := http.Get(url)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestRunReadyAndSignal(t *testing.T) {
	c := newConfig(t, tgz(t, fakeAdapter("fake", rpc.InterfaceVersion, `"api"`)...))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exit := make(chan int, 1)
	go func() { exit <- c.Run(ctx) }()
	ready := "http://" + c.HealthAddr + "/readyz"
	waitFor(t, "the health port", func() bool { return get("http://"+c.HealthAddr+"/healthz") == http.StatusOK })
	waitFor(t, "ready", func() bool { return get(ready) == http.StatusOK })
	cancel() // SIGTERM to the supervisor
	select {
	case code := <-exit:
		if code != 7 {
			t.Errorf("exit %d, want the adapter's 7 (it got SIGTERM)", code)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the supervisor did not exit")
	}
}

// fakeHost is the controller's host API, refusing the first alert as a
// controller that is not up yet.
type fakeHost struct {
	*httptest.Server
	calls     atomic.Int32
	mu        sync.Mutex
	delivered []rpc.AlertRequest
}

func newFakeHost(t *testing.T) *fakeHost {
	h := &fakeHost{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != rpc.PathAlert || !rpc.Authorized(r, "secret") {
			rpc.WriteError(w, rpc.ErrUnauthorized)
			return
		}
		if h.calls.Add(1) == 1 {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		var req rpc.AlertRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		h.mu.Lock()
		h.delivered = append(h.delivered, req)
		h.mu.Unlock()
		rpc.WriteJSON(w, http.StatusOK, struct{}{})
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeHost) alerts() []rpc.AlertRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.delivered)
}

func TestRunFailureAlertsOnce(t *testing.T) {
	broken := fakeAdapter("fake", rpc.InterfaceVersion, `"api"`)
	broken[1].body = "package main\n\nfunc main() { undefinedThing() }\n"
	cases := map[string]struct {
		source []entry
		want   string
	}{
		"build":      {broken, "undefined: undefinedThing"},
		"self-check": {fakeAdapter("fake", 99, `"api"`), "interface version 99"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			host := newFakeHost(t)
			c := newConfig(t, tgz(t, tc.source...))
			c.HostURL = host.URL
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			exit := make(chan int, 1)
			go func() { exit <- c.Run(ctx) }()
			waitFor(t, "the alert", func() bool { return len(host.alerts()) > 0 })
			time.Sleep(100 * time.Millisecond) // ten retry periods: no second alert
			got := host.alerts()
			if len(got) != 1 || got[0].Kind != AlertKind || !strings.Contains(got[0].Text, tc.want) || !strings.Contains(got[0].Text, "connection conn") {
				t.Fatalf("alerts %+v, want one %s alert with %q", got, AlertKind, tc.want)
			}
			if code := get("http://" + c.HealthAddr + "/readyz"); code != http.StatusServiceUnavailable {
				t.Errorf("readyz %d, want 503", code)
			}
			select {
			case code := <-exit:
				t.Fatalf("the supervisor exited %d; it should stay up", code)
			default:
			}
			cancel()
			if code := <-exit; code != 0 {
				t.Errorf("exit %d after SIGTERM, want 0", code)
			}
			if got := binaries(t, c); name == "build" && len(got) != 0 {
				t.Errorf("a failed build left %v", got)
			}
		})
	}
}

// TestKitAdapter builds an adapter on the worktree's adapterkit/serve, packed
// as configure packs it (non-test Go, go.mod, go.sum), with the module cache
// this machine has, so it needs no network.
func TestKitAdapter(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an adapter on adapterkit")
	}
	kit, err := filepath.Abs("../../adapterkit")
	if err != nil {
		t.Fatal(err)
	}
	var files []entry
	err = filepath.WalkDir(kit, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(kit, path)
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if n := d.Name(); strings.HasSuffix(n, "_test.go") || !(strings.HasSuffix(n, ".go") || n == "go.mod" || n == "go.sum") {
			return nil
		}
		b, err := os.ReadFile(path)
		files = append(files, entry{name: "adapterkit/" + filepath.ToSlash(rel), body: string(b)})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sum, err := os.ReadFile(filepath.Join(kit, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files,
		entry{name: "adapters/fake/go.mod", body: "module github.com/jgchn/jingles/adapters/fake\n\ngo 1.27\n\nrequire github.com/jgchn/jingles/adapterkit v0.0.0\n\nreplace github.com/jgchn/jingles/adapterkit => ../../adapterkit\n"},
		entry{name: "adapters/fake/go.sum", body: string(sum)},
		entry{name: "adapters/fake/main.go", body: `package main

import (
	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/serve"
)

func main() { serve.Main(adapter.Info{Name: "fake", Capabilities: []adapter.Capability{adapter.CapAPI}}) }
`})
	c := newConfig(t, tgz(t, files...))
	c.GoModCache = goEnv(t, "GOMODCACHE")
	t.Setenv("GOPROXY", "off")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exit := make(chan int, 1)
	go func() { exit <- c.Run(ctx) }()
	waitFor(t, "ready", func() bool {
		select {
		case code := <-exit:
			t.Fatalf("the supervisor exited %d", code)
		default:
		}
		return get("http://"+c.HealthAddr+"/readyz") == http.StatusOK
	})
	cancel()
	if code := <-exit; code != 0 {
		t.Errorf("exit %d, want 0 (serve shuts down cleanly on SIGTERM)", code)
	}
}
