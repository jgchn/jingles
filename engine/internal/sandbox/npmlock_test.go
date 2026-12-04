package sandbox

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLockProblem(t *testing.T) {
	for _, tc := range []struct {
		lock    string
		refused bool
	}{
		{`{"packages": {"": {"name": "a"}, "node_modules/x": {"resolved": "` + registryTGZ + `"}}}`, false},
		{`{"dependencies": {"x": {"version": "npm:y@1.0.0", "resolved": "` + registryTGZ + `"}}}`, false},
		{`{"packages": {"node_modules/x": {"resolved": null}}}`, false},
		{`{"packages": {"node_modules/x": {"resolved": "git+https://github.com/a/x"}}}`, true},
		{`{"packages": {"node_modules/x": {"resolved": "file:../x"}}}`, true},
		{`{"packages": {"node_modules/x": {"resolved": "link:../x"}}}`, true},
		{`{"packages": {"node_modules/x": {"resolved": "packages/x", "link": true}}}`, true},
		{`{"packages": {"node_modules/x": {"resolved": "https://evil.example/x.tgz"}}}`, true},
		{`{"packages": {"node_modules/x": {"resolved": "https://registry.npmjs.org.evil/x"}}}`, true},
		{`{"packages": {"node_modules/x": {"resolved": 5}}}`, true},
		{`{"dependencies": {"a": {"dependencies": {"x": {"version": "file:../x"}}}}}`, true},
		{`{"dependencies": {"x": {"version": "github:a/x"}}}`, true},
		{`[]`, true},
	} {
		var lock any
		if err := json.Unmarshal([]byte(tc.lock), &lock); err != nil {
			t.Fatal(err)
		}
		if got := LockProblem(lock); (got != "") != tc.refused {
			t.Errorf("LockProblem(%s) = %q", tc.lock, got)
		}
	}
}

func TestDirProblem(t *testing.T) {
	for _, tc := range []struct {
		files   map[string]string
		refused bool
	}{
		{map[string]string{}, true}, // package.json without a lockfile
		{map[string]string{"package-lock.json": goodLock}, false},
		{map[string]string{"npm-shrinkwrap.json": goodLock}, false},
		{map[string]string{"npm-shrinkwrap.json": goodLock, "package-lock.json": goodLock}, false},
		{map[string]string{"npm-shrinkwrap.json": goodLock, "package-lock.json": "not json"}, true},
		{map[string]string{"package-lock.json": `{"dependencies": {"x": {"version": "file:x"}}}`}, true},
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "package.json"), "{}")
		for name, content := range tc.files {
			write(t, filepath.Join(dir, name), content)
		}
		if got := DirProblem(dir); (got != "") != tc.refused {
			t.Errorf("DirProblem(%v) = %q", tc.files, got)
		}
	}
}

// npm ci prefers npm-shrinkwrap.json, so a clean package-lock.json does not vouch
// for it.
func TestNpmLockRefusesABadShrinkwrapBesideACleanPackageLock(t *testing.T) {
	for _, dep := range []string{"file:../evil", "git+https://github.com/a/x", "link:../x"} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "package-lock.json"), goodLock)
		write(t, filepath.Join(dir, "npm-shrinkwrap.json"), `{"packages": {"node_modules/x": {"resolved": "`+dep+`"}}}`)
		if why := DirProblem(dir); !strings.HasPrefix(why, "npm-shrinkwrap.json: ") {
			t.Errorf("%s: DirProblem = %q", dep, why)
		}
		var out bytes.Buffer
		if code := NpmLockMain([]string{dir}, &out); code != 1 || !strings.Contains(out.String(), "npm-shrinkwrap.json") {
			t.Errorf("NpmLockMain = %d, %q", code, out.String())
		}
	}
}

func TestNpmLockRefusesADanglingLockfileSymlink(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "package-lock.json"), goodLock)
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "npm-shrinkwrap.json")); err != nil {
		t.Fatal(err)
	}
	if DirProblem(dir) == "" {
		t.Error("a dangling shrinkwrap was accepted")
	}
}

func TestNpmLockMain(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "package-lock.json"), goodLock)
	var out bytes.Buffer
	if code := NpmLockMain([]string{dir}, &out); code != 0 || out.Len() != 0 {
		t.Errorf("clean dir: %d, %q", code, out.String())
	}
	if code := NpmLockMain(nil, &out); code != 2 {
		t.Errorf("no args: %d", code)
	}
}
