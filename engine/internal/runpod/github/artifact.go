package github

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/runner"
)

// jingles-gh-get --artifact ID FILE DEST [--gzip]: one file out of an Actions
// artifact of this run's head, written into the worktree, so a PR agent can
// commit what CI produced (a golden its tests now need, say) without unzipping
// anything itself. api-proxy grants the download (actions.artifacts.read) and
// passes the zip whole; this command checks the artifact is from a run on the
// head the worktree checked out, in the repo itself (not a fork), and keeps the
// file inside the worktree, out of .git. --gzip stores it gzip-compressed
// (level 9, no name, mtime 0), as repos that commit large goldens compressed
// want; DEST then ends in .gz.

// ArtifactUsage is printed with every rejection of --artifact.
const ArtifactUsage = "usage: jingles-gh-get [--connection NAME] --artifact ARTIFACT_ID FILE_IN_ZIP DEST_IN_WORKTREE [--gzip]"

// MaxArtifactFile caps the one file taken out of an artifact, uncompressed.
const MaxArtifactFile = 64 << 20

// artifact is the part of GitHub's artifact answer the checks read.
type artifact struct {
	Name        string `json:"name"`
	Expired     bool   `json:"expired"`
	WorkflowRun struct {
		ID               int64  `json:"id"`
		RepositoryID     int64  `json:"repository_id"`
		HeadRepositoryID int64  `json:"head_repository_id"`
		HeadSHA          string `json:"head_sha"`
	} `json:"workflow_run"`
}

type artifactArgs struct {
	id, file, dest string
	gzip           bool
}

func parseArtifactArgs(args []string) (artifactArgs, error) {
	var a artifactArgs
	var pos []string
	for _, arg := range args {
		switch {
		case arg == "--gzip":
			a.gzip = true
		case strings.HasPrefix(arg, "-"):
			return a, fmt.Errorf("unknown flag %s", arg)
		default:
			pos = append(pos, arg)
		}
	}
	if len(pos) != 3 {
		return a, errors.New("want an artifact id, a file in its zip, and a destination")
	}
	a.id, a.file, a.dest = pos[0], pos[1], pos[2]
	if n, err := strconv.ParseInt(a.id, 10, 64); err != nil || n <= 0 {
		return a, fmt.Errorf("artifact id %q is not a number", a.id)
	}
	if a.file == "" || strings.HasPrefix(a.file, "/") || strings.Contains(a.file, "\\") {
		return a, fmt.Errorf("file %q is not a path inside the zip", a.file)
	}
	if a.gzip && !strings.HasSuffix(a.dest, ".gz") {
		return a, errors.New("with --gzip the destination ends in .gz")
	}
	return a, nil
}

// artifactDest is dest as a path inside the worktree, out of .git, never a link.
func artifactDest(dest string) (string, error) {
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

// fromZip is the one file named name in the zip, at most MaxArtifactFile bytes.
func fromZip(body []byte, name string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, fmt.Errorf("the artifact is not a zip: %v", err)
	}
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		if f.FileInfo().IsDir() {
			return nil, fmt.Errorf("%s is a directory in the artifact", name)
		}
		if f.UncompressedSize64 > MaxArtifactFile {
			return nil, fmt.Errorf("%s is %d bytes, over the %d this takes", name, f.UncompressedSize64, MaxArtifactFile)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		data, err := io.ReadAll(io.LimitReader(rc, MaxArtifactFile+1))
		if err != nil {
			return nil, err
		}
		if len(data) > MaxArtifactFile {
			return nil, fmt.Errorf("%s is over the %d bytes this takes", name, MaxArtifactFile)
		}
		return data, nil
	}
	return nil, fmt.Errorf("the artifact has no %s (names are paths from its root)", name)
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

// artifactMain is jingles-gh-get --artifact; it returns the exit code.
func artifactMain(ctx context.Context, conn string, args []string, stdout, stderr io.Writer) int {
	fail := func(code int, format string, v ...any) int {
		fmt.Fprintf(stderr, "jingles-gh-get: "+format+"\n", v...)
		if code == runner.ExitUsage {
			fmt.Fprintln(stderr, ArtifactUsage)
		}
		return code
	}
	a, err := parseArtifactArgs(args)
	if err != nil {
		return fail(runner.ExitUsage, "%v", err)
	}
	if os.Getenv(runner.EnvCheckout) != string(core.CheckoutWrite) {
		return fail(runner.ExitUsage, "--artifact writes into the worktree, so it needs a write checkout")
	}
	head := os.Getenv(runner.EnvStartHead)
	if head == "" {
		return fail(runner.ExitUsage, "$%s is not set", runner.EnvStartHead)
	}
	rc, err := readRunContext()
	if err != nil {
		return fail(runner.ExitUsage, "%v", err)
	}
	repo, _, ok := strings.Cut(rc.Subject.ID, "#")
	if !ok || rc.Kind != core.KindPR {
		return fail(runner.ExitUsage, "--artifact is for a PR run, and this run's subject is %s", rc.Subject)
	}
	dest, err := artifactDest(a.dest)
	if err != nil {
		return fail(runner.ExitUsage, "%v", err)
	}
	c, err := runner.NewProxyClientFromEnv()
	if err != nil {
		return fail(runner.ExitUsage, "%v", err)
	}
	get := func(path string) ([]byte, int) {
		resp, err := c.Do(ctx, http.MethodGet, "/"+conn+"/repos/"+repo+path, nil)
		if err != nil {
			return nil, fail(runner.ExitFailed, "%v", err)
		}
		if ref := resp.Refusal(); ref != nil {
			return nil, fail(runner.ExitRefused, "refused: %s", ref.Refused)
		}
		if !resp.OK() {
			return nil, fail(runner.ExitFailed, "GET %s: HTTP %d: %s", path, resp.Status, bytes.TrimSpace(resp.Body))
		}
		return resp.Body, 0
	}

	body, code := get("/actions/artifacts/" + a.id)
	if code != 0 {
		return code
	}
	var art artifact
	if err := json.Unmarshal(body, &art); err != nil {
		return fail(runner.ExitFailed, "reading artifact %s: %v", a.id, err)
	}
	switch {
	case art.Expired:
		return fail(runner.ExitFailed, "artifact %s (%s) has expired", a.id, art.Name)
	case art.WorkflowRun.HeadSHA != head:
		return fail(runner.ExitUsage, "artifact %s (%s) is from a run on %s, not this run's head %s", a.id, art.Name, art.WorkflowRun.HeadSHA, head)
	case art.WorkflowRun.RepositoryID == 0 || art.WorkflowRun.HeadRepositoryID != art.WorkflowRun.RepositoryID:
		return fail(runner.ExitUsage, "artifact %s (%s) is from a fork's run", a.id, art.Name)
	}

	zipped, code := get("/actions/artifacts/" + a.id + "/zip")
	if code != 0 {
		return code
	}
	data, err := fromZip(zipped, a.file)
	if err != nil {
		return fail(runner.ExitFailed, "%v", err)
	}
	sum := sha256.Sum256(data)
	out := data
	if a.gzip {
		if out, err = gzipped(data); err != nil {
			return fail(runner.ExitFailed, "%v", err)
		}
	}
	if err := os.WriteFile(dest, out, 0o644); err != nil {
		return fail(runner.ExitFailed, "%v", err)
	}
	fmt.Fprintf(stdout, "wrote %s: %s from artifact %s (%s) of run %d at %s, %d bytes, sha256 %x\n",
		a.dest, a.file, a.id, art.Name, art.WorkflowRun.ID, head[:min(12, len(head))], len(data), sum)
	return 0
}
