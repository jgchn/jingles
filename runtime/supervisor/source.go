package supervisor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Limits on a source tarball. A ConfigMap holds at most 1 MiB, so anything
// near these is not a rendered adapter.
const (
	maxArchive = 4 << 20  // compressed
	maxTotal   = 64 << 20 // unpacked, all files
	maxFile    = 16 << 20 // unpacked, one file
	maxEntries = 20000
)

// Unpack writes the gzipped tarball r into dir, which must not exist yet, and
// returns the source hash: the SHA-256 of every file's path and content in
// path order. It hashes the files rather than the archive so the same source
// keys the same cached binary however it was packed. Only regular files and
// directories with local paths are accepted (no absolute paths, no "..", no
// links or devices), every file is written 0644, and the limits above apply.
func Unpack(r io.Reader, dir string) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxArchive+1))
	if err != nil {
		return "", fmt.Errorf("source: %w", err)
	}
	if len(b) > maxArchive {
		return "", fmt.Errorf("source: over %d bytes compressed", maxArchive)
	}
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return "", fmt.Errorf("source: %w", err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", err
	}
	tr := tar.NewReader(zr)
	sums := map[string]string{}
	var total int64
	for n := 0; ; n++ {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("source: %w", err)
		}
		if n >= maxEntries {
			return "", fmt.Errorf("source: more than %d entries", maxEntries)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !filepath.IsLocal(name) || path.Clean(name) != name || strings.Contains(name, `\`) {
			return "", fmt.Errorf("source: entry %q is not a local path", h.Name)
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeXGlobalHeader:
			continue
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", fmt.Errorf("source: %w", err)
			}
			continue
		case tar.TypeReg:
		default:
			return "", fmt.Errorf("source: entry %q is not a file or directory", h.Name)
		}
		if _, dup := sums[name]; dup {
			return "", fmt.Errorf("source: %q is listed twice", name)
		}
		if h.Size > maxFile {
			return "", fmt.Errorf("source: %q is over %d bytes", name, maxFile)
		}
		if total += h.Size; total > maxTotal {
			return "", fmt.Errorf("source: over %d bytes unpacked", maxTotal)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return "", fmt.Errorf("source: %w", err)
		}
		sum, err := writeFile(target, tr)
		if err != nil {
			return "", fmt.Errorf("source: %s: %w", name, err)
		}
		sums[name] = sum
	}
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(sums)) {
		fmt.Fprintf(h, "%s\x00%s\n", name, sums[name])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// writeFile copies r to a new file at path and returns its content's SHA-256.
func writeFile(path string, r io.Reader) (string, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return hex.EncodeToString(h.Sum(nil)), err
}
