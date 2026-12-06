package ghapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghconf"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// ArtifactFilePath, under a GitHub connection, reads one file out of an Actions
// artifact of the run's PR head: GET /artifact-file?artifact=ID&file=PATH, PATH
// from the artifact's root. It is the action that downloads the artifact's zip
// (actions.artifacts.read), passing its zip whole, and it answers with the file
// alone, so a PR agent can commit what CI produced (a golden its tests now need,
// say) without unzipping anything. The artifact must be from a run on the run's
// head, in the repo itself (not a fork), and not expired.
const ArtifactFilePath = "/artifact-file"

// MaxArtifactFile caps the one file taken out of an artifact, uncompressed. It
// stays under the adapter RPC's 64 MiB body once base64 encodes it.
const MaxArtifactFile = 32 << 20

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

// check refuses an artifact that is not from a run on head in the repo itself.
func (a *artifact) check(id, head string) *refusal {
	switch {
	case a.Expired:
		return deny("artifact %s (%s) has expired", id, a.Name)
	case a.WorkflowRun.HeadSHA != head:
		return deny("artifact %s (%s) is from a run on %s, not this run's head %s", id, a.Name, a.WorkflowRun.HeadSHA, head)
	case a.WorkflowRun.RepositoryID == 0 || a.WorkflowRun.HeadRepositoryID != a.WorkflowRun.RepositoryID:
		return deny("artifact %s (%s) is from a fork's run", id, a.Name)
	}
	return nil
}

// serveArtifactFile handles ArtifactFilePath: the checks any read passes, for the
// zip's download, then the artifact's checks, the download, and the one file.
func (p *API) serveArtifactFile(ctx context.Context, w http.ResponseWriter, r *http.Request, c *call) {
	if r.Method != http.MethodGet {
		p.refuse(ctx, w, c, deny("an artifact file is a GET"))
		return
	}
	if ref := p.prepare(ctx, c); ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	if !c.own || c.run.Subject.Kind != ghcore.KindPR {
		p.refuse(ctx, w, c, deny("an artifact file is read for the run's own PR, and this run's subject is %s", c.run.Subject))
		return
	}
	q, err := singleQuery(r.URL.RawQuery)
	if err != nil {
		p.refuse(ctx, w, c, deny("%v", err))
		return
	}
	id, file := q.Get("artifact"), q.Get("file")
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 || len(q) != 2 {
		p.refuse(ctx, w, c, deny("want ?artifact=ID&file=PATH, ID a number"))
		return
	}
	if file == "" || strings.HasPrefix(file, "/") || strings.Contains(file, "\\") {
		p.refuse(ctx, w, c, deny("file %q is not a path inside the zip", file))
		return
	}
	meta := "/repos/" + ghclient.RefOf(c.run.Subject).Repo + "/actions/artifacts/" + id
	req, ref := p.classifyREST(ctx, c, &http.Request{
		Method: http.MethodGet, URL: &url.URL{Path: meta + "/zip"}, Header: http.Header{}, Body: http.NoBody,
	})
	if ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	c.entry.Action = req.Action
	c.entry.Summary = fmt.Sprintf("%s: %s from artifact %s", req.Action, file, id)
	a := c.voc.Actions[req.Action]
	switch {
	case c.readEntry(req.Action) == nil:
		ref = deny("%s is not granted to %s", req.Action, c.run.Agent)
	case a.RedirectBody != ghconf.RedirectWhole:
		ref = deny("%s must pass an artifact's zip whole (redirect_body: whole)", req.Action)
	default:
		ref = p.bind(ctx, c, req, bindRead)
	}
	if ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	if err := c.log.Count(ctx); err != nil {
		p.refuse(ctx, w, c, deny("%v", err))
		return
	}
	if _, ok := p.begin(ctx, w, c); !ok {
		return
	}

	resp, err := p.d.GitHub.REST(ctx, ghcore.RESTRequest{Token: ghcore.TokenRead, Method: http.MethodGet, Path: meta})
	if err != nil || resp.Status/100 != 2 {
		p.answer(w, c, resp, err)
		return
	}
	var art artifact
	if err := json.Unmarshal(resp.Body, &art); err != nil {
		p.fail(ctx, w, c, core.AuditFailed, &refusal{status: http.StatusBadGateway, reason: fmt.Sprintf("reading artifact %s: %v", id, err)})
		return
	}
	if ref := art.check(id, c.run.Version); ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	resp, err = p.d.GitHub.REST(ctx, ghcore.RESTRequest{Token: ghcore.TokenRead, Method: http.MethodGet, Path: req.Path, Header: acceptHeader(c)})
	if err == nil {
		if resp, ref, err = p.followRedirect(ctx, resp, a); ref == nil && err == nil {
			ref = capBody(resp, false)
		}
		if ref != nil {
			p.fail(ctx, w, c, core.AuditFailed, ref)
			return
		}
	}
	if err != nil || resp.Status/100 != 2 {
		p.answer(w, c, resp, err)
		return
	}
	data, ref := fromZip(resp.Body, file)
	if ref != nil {
		p.fail(ctx, w, c, core.AuditFailed, ref)
		return
	}
	c.entry.Outcome, c.entry.Status = core.AuditOK, http.StatusOK
	c.entry.Reason = fmt.Sprintf("artifact %s (%s) of run %d", id, art.Name, art.WorkflowRun.ID)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// answer records GitHub's answer (or its absence) and passes it on.
func (p *API) answer(w http.ResponseWriter, c *call, resp *ghcore.Response, err error) {
	c.entry.Outcome, c.entry.Reason = outcome(resp, err, false)
	if resp == nil {
		writeJSON(w, http.StatusBadGateway, core.Refusal{Refused: c.entry.Reason, Action: c.entry.Action})
		return
	}
	c.entry.Status = resp.Status
	writeResponse(w, c, resp)
}

// fromZip is the one file named name in the zip, at most MaxArtifactFile bytes.
func fromZip(body []byte, name string) ([]byte, *refusal) {
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, &refusal{status: http.StatusBadGateway, reason: fmt.Sprintf("the artifact is not a zip: %v", err)}
	}
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		if f.FileInfo().IsDir() {
			return nil, deny("%s is a directory in the artifact", name)
		}
		if f.UncompressedSize64 > MaxArtifactFile {
			return nil, deny("%s is %d bytes, over the %d an artifact file may be", name, f.UncompressedSize64, MaxArtifactFile)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, &refusal{status: http.StatusBadGateway, reason: err.Error()}
		}
		defer rc.Close()
		// The size in the zip's directory is the zip's claim; the read is capped too.
		data, err := io.ReadAll(io.LimitReader(rc, MaxArtifactFile+1))
		switch {
		case err != nil:
			return nil, &refusal{status: http.StatusBadGateway, reason: err.Error()}
		case len(data) > MaxArtifactFile:
			return nil, deny("%s is over the %d bytes an artifact file may be", name, MaxArtifactFile)
		}
		return data, nil
	}
	return nil, &refusal{status: http.StatusNotFound, reason: fmt.Sprintf("the artifact has no %s (names are paths from its root)", name)}
}
