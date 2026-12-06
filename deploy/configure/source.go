package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// repoModule is the import path prefix of this repo's modules, each in the
// directory its path names (adapterkit, adapters/<name>).
const repoModule = "github.com/jgchn/jingles/"

// maxSourceBytes keeps an adapter's source ConfigMap appliable with a plain
// `kubectl apply`: it copies the object, binaryData base64-encoded, into the
// last-applied annotation, and annotations take 256 KiB in all, well under the
// 1 MiB object limit.
const maxSourceBytes = 180 << 10

// sourceTarball is what an adapter pod builds adapter name from: the packages
// its main package and its run-pod tools' packages (tools, relative to the
// adapter dir) reach in adapters/<name> and adapterkit (their non-test Go
// files) and both modules' go.mod and go.sum, at their paths in the repo, so the
// replace directives resolve. Packages the build does not reach (tests' mocks,
// the conformance suite, the controller's side of the wire) stay out, so a
// change to one does not roll the adapter's pods. Entries are sorted with fixed
// times, owners, and modes, so the bytes change only with the content.
func sourceTarball(repo, name string, tools ...string) ([]byte, error) {
	adapterDir := path.Join("adapters", name)
	modules := []string{adapterDir, "adapterkit"}
	files := map[string]bool{}
	for _, m := range modules {
		for _, f := range []string{"go.mod", "go.sum"} {
			if _, err := os.Stat(filepath.Join(repo, m, f)); err == nil {
				files[path.Join(m, f)] = true
			} else if f == "go.mod" {
				return nil, fmt.Errorf("adapter %s: %w", name, err)
			}
		}
	}
	seen := map[string]bool{}
	queue := []string{adapterDir}
	for _, pkg := range tools {
		queue = append(queue, path.Join(adapterDir, pkg))
	}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		goFiles, imports, err := packageFiles(filepath.Join(repo, dir))
		if err != nil {
			return nil, fmt.Errorf("adapter %s: %w", name, err)
		}
		for _, f := range goFiles {
			files[path.Join(dir, f)] = true
		}
		for _, imp := range imports {
			rel, ok := strings.CutPrefix(imp, repoModule)
			if !ok {
				continue // the standard library or a third-party module
			}
			if !slices.ContainsFunc(modules, func(m string) bool { return rel == m || strings.HasPrefix(rel, m+"/") }) {
				return nil, fmt.Errorf("adapter %s: %s imports %s; an adapter may import only adapterkit and its own module", name, dir, imp)
			}
			queue = append(queue, rel)
		}
	}

	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(zw)
	for _, f := range slices.Sorted(maps.Keys(files)) {
		b, err := os.ReadFile(filepath.Join(repo, f))
		if err != nil {
			return nil, err
		}
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: f, Size: int64(len(b)), Mode: 0o644, Format: tar.FormatUSTAR}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(b); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	if buf.Len() > maxSourceBytes {
		return nil, fmt.Errorf("adapter %s: its source tarball is %d bytes; a ConfigMap kubectl apply takes holds about %d", name, buf.Len(), maxSourceBytes)
	}
	return buf.Bytes(), nil
}

// packageFiles are the non-test Go files of the package in dir and what they
// import. A file built only with the ignore tag (a generator) is no part of it.
func packageFiles(dir string) (files, imports []string, _ error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, parser.ImportsOnly|parser.ParseComments)
		if err != nil {
			return nil, nil, err
		}
		if ignored(f.Comments) {
			continue
		}
		files = append(files, n)
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return nil, nil, err
			}
			imports = append(imports, p)
		}
	}
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("no Go package in %s", dir)
	}
	return files, imports, nil
}

func ignored(comments []*ast.CommentGroup) bool {
	for _, g := range comments {
		for _, c := range g.List {
			if c.Text == "//go:build ignore" {
				return true
			}
		}
	}
	return false
}

// sourceHash names an adapter's source ConfigMap: a new name for every change,
// so a change is a new pod spec and the old ConfigMap stays for a rollback.
func sourceHash(tarball []byte) string {
	sum := sha256.Sum256(tarball)
	return hex.EncodeToString(sum[:])[:10]
}
