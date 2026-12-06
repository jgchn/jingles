package github

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/runner"
)

// jingles-gh api GET PATH --output DEST [--gzip] saves the answer's body into the
// worktree instead of printing it, for a file an agent commits as it came (one
// out of a CI artifact, say). DEST is inside the worktree, out of .git, never
// through a link. --gzip stores it gzip-compressed (level 9, no name, mtime 0),
// as repos that commit large files compressed want; DEST then ends in .gz.

// saveDest is dest as a path inside the worktree, out of .git, never a link.
func saveDest(dest string) (string, error) {
	if os.Getenv(runner.EnvCheckout) != string(core.CheckoutWrite) {
		return "", fmt.Errorf("--output writes into the worktree, so it needs a write checkout")
	}
	wt := os.Getenv(core.EnvWorktree)
	if wt == "" {
		return "", fmt.Errorf("$%s is not set", core.EnvWorktree)
	}
	clean := filepath.Clean(dest)
	if filepath.IsAbs(dest) || !filepath.IsLocal(clean) {
		return "", fmt.Errorf("%s is not a path inside the worktree", dest)
	}
	if first, _, _ := strings.Cut(filepath.ToSlash(clean), "/"); first == ".git" {
		return "", fmt.Errorf("%s is in .git", dest)
	}
	root, err := resolved(wt)
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, clean)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	// A directory on the way that is a link must still land inside the worktree.
	dir, err := resolved(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	if !within(dir, root) {
		return "", fmt.Errorf("%s leaves the worktree", dest)
	}
	path = filepath.Join(dir, filepath.Base(path))
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a link", dest)
	}
	return path, nil
}

// gzipped is data compressed as --gzip stores it: level 9, no name, mtime 0.
func gzipped(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// save writes data to path, gzipped when asked, and says what it wrote.
func save(path, dest string, data []byte, gz bool) (string, error) {
	sum := sha256.Sum256(data)
	out := data
	if gz {
		var err error
		if out, err = gzipped(data); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %s: %d bytes, sha256 %x", dest, len(data), sum), nil
}
