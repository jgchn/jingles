package podkit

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
)

// Saving a file into the worktree as it came, for a file an agent commits
// unchanged (one out of a CI artifact, say): jingles-save, and the tools that
// save an answer (jingles-gh api GET --output). The destination is inside the
// worktree, out of .git, never through a link. Gzip stores it compressed (level
// 9, no name, mtime 0), as repos that commit large files compressed want; the
// destination then ends in .gz.

// SaveDest is dest as a path inside the worktree, out of .git, never a link.
// It needs a write checkout.
func SaveDest(dest string) (string, error) {
	if os.Getenv(core.EnvCheckout) != string(core.CheckoutWrite) {
		return "", fmt.Errorf("saving writes into the worktree, so it needs a write checkout")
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
	if rel, err := filepath.Rel(root, dir); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s leaves the worktree", dest)
	}
	path = filepath.Join(dir, filepath.Base(path))
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%s is a link", dest)
	}
	return path, nil
}

func resolved(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// Gzip is data compressed as a gzipped save stores it: level 9, no name,
// mtime 0, so the same data is always the same bytes.
func Gzip(data []byte) ([]byte, error) {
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

// Save writes data to path, which SaveDest gave for dest, gzipped when asked,
// and says what it wrote.
func Save(path, dest string, data []byte, gz bool) (string, error) {
	sum := sha256.Sum256(data)
	out := data
	if gz {
		var err error
		if out, err = Gzip(data); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %s: %d bytes, sha256 %x", dest, len(data), sum), nil
}
