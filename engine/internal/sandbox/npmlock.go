package sandbox

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// npm ci fetches only from the registry when every lockfile entry resolves to it.
// A git, file:, link:, or other-host source would make npm clone or copy something
// outside the controlled registry, so such a lockfile is refused and npm is skipped
// for its project.

// lockfiles npm ci may read; it prefers npm-shrinkwrap.json, so both are checked.
var lockfiles = []string{"npm-shrinkwrap.json", "package-lock.json"}

// LockProblem says why a parsed lockfile is refused, or "" if every source is the
// registry.
func LockProblem(lock any) string {
	if _, ok := lock.(map[string]any); !ok {
		return "not a JSON object"
	}
	var why string
	walkEntries(lock, func(e map[string]any) bool {
		resolved, hasResolved := e["resolved"]
		if truthy(e["link"]) {
			why = fmt.Sprintf("link entry %s", quote(resolved))
			return false
		}
		if hasResolved && resolved != nil {
			s, ok := resolved.(string)
			if !ok || !strings.HasPrefix(s, NpmRegistry) {
				why = fmt.Sprintf("non-registry source %s", quote(resolved))
				return false
			}
		}
		// v1 lockfiles put git, file: and link: specs in version; npm: is an alias.
		if v, ok := e["version"].(string); ok && strings.Contains(v, ":") && !strings.HasPrefix(v, "npm:") {
			why = fmt.Sprintf("non-registry version %s", quote(v))
			return false
		}
		return true
	})
	return why
}

// walkEntries visits every package entry, lockfile v2/v3 packages and v1 nested
// dependencies, until visit returns false.
func walkEntries(node any, visit func(map[string]any) bool) bool {
	m, ok := node.(map[string]any)
	if !ok {
		return true
	}
	for _, key := range []string{"packages", "dependencies"} {
		children, ok := m[key].(map[string]any)
		if !ok {
			continue
		}
		for _, child := range children {
			if c, ok := child.(map[string]any); ok {
				if !visit(c) || !walkEntries(c, visit) {
					return false
				}
			}
		}
	}
	return true
}

// truthy is Python's truth for a JSON value, as the lockfile check has always used.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func quote(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// DirProblem says why npm ci is refused in a project dir (one with package.json),
// or "" if it has a lockfile and every lockfile there passes LockProblem. A
// lockfile that is a dangling symlink counts as present and unreadable.
func DirProblem(dir string) string {
	var found []string
	for _, name := range lockfiles {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			found = append(found, name)
		}
	}
	if len(found) == 0 {
		return "no lockfile"
	}
	for _, name := range found {
		why := ""
		b, err := os.ReadFile(filepath.Join(dir, name))
		var lock any
		if err == nil {
			err = json.Unmarshal(b, &lock)
		}
		if err != nil {
			why = fmt.Sprintf("unreadable: %v", err)
		} else {
			why = LockProblem(lock)
		}
		if why != "" {
			return name + ": " + why
		}
	}
	return ""
}

// NpmLockMain is NpmLockCommand: `jingles-npm-lock <project dir>` exits 0 if npm
// ci may run there, else 1 with the reason on stdout.
func NpmLockMain(args []string, stdout io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stdout, "usage: jingles-npm-lock <project dir>")
		return 2
	}
	if why := DirProblem(args[0]); why != "" {
		fmt.Fprintln(stdout, why)
		return 1
	}
	return 0
}
