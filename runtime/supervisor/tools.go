package supervisor

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// buildTools builds each of tools into its own directory for key under the
// cache's tools dir, as core.ToolsDir lays it out, and then points the
// current link at it, which is what run pods launched from then on mount. It
// builds into a temporary directory and renames it into place, so a run never
// mounts a partial set; a directory for key already there is reused. The
// directory current pointed at before stays, for runs that pinned it, and
// any older one goes. It reports whether the tools were cached.
func (c *Config) buildTools(ctx context.Context, key string, tools []adapter.Tool) (bool, error) {
	root := core.ToolsDir(c.CacheDir)
	dir := filepath.Join(root, key)
	cached := true
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		cached = false
		if err := c.buildToolsInto(ctx, root, dir, tools); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	}
	return cached, swapCurrent(root, key)
}

func (c *Config) buildToolsInto(ctx context.Context, root, dir string, tools []adapter.Tool) error {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, ".tmp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	// Run pods run as another user than the adapter's pod.
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	for _, t := range tools {
		cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(tmp, t.Name), t.Package)
		cmd.Dir = filepath.Join(c.srcDir(), "adapters", c.Adapter)
		cmd.Env = c.goEnv()
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return &buildError{err: err, output: "tool " + t.Name + ": " + out.String()}
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		// Another pod building the same source got there first.
		if _, serr := os.Stat(dir); serr == nil {
			return nil
		}
		return err
	}
	return nil
}

// swapCurrent points root/current at key, replacing the link in one rename,
// and removes every key directory but key and the one current named before.
func swapCurrent(root, key string) error {
	link := filepath.Join(root, core.ToolsCurrent)
	prev, _ := os.Readlink(link)
	if prev == key {
		return nil
	}
	tmp := filepath.Join(root, ".link-"+rand.Text())
	if err := os.Symlink(key, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if n := e.Name(); e.IsDir() && n != key && n != prev && n[0] != '.' {
			errs = append(errs, os.RemoveAll(filepath.Join(root, n)))
		}
	}
	return errors.Join(errs...)
}
