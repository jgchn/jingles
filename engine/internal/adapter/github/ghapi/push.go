package ghapi

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"

	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
)

var fullSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// servePush handles the built-in push: pr.push, or with Create the create-ref
// variant. It passes the same checks as any write, then the Pusher runs the push
// checks and pushes; the proxy never trusts the pod's claim about the bundle.
func (p *API) servePush(ctx context.Context, w http.ResponseWriter, r *http.Request, c *call) {
	if r.Method != http.MethodPost {
		p.refuse(ctx, w, c, deny("a push is a POST"))
		return
	}
	if ref := p.prepare(ctx, c); ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	// A push targets the run's own subject, so it is refused outright on any other
	// connection, even one that lists the same repo.
	if !c.own {
		p.refuse(ctx, w, c, deny("a push goes to the run's own connection, %s", c.run.Subject.Origin))
		return
	}
	var pr core.PushRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&pr); err != nil {
		p.refuse(ctx, w, c, deny("bad push request: want a JSON object with commit, branch, and create"))
		return
	}
	builtin := config.BuiltinPush
	if pr.Create {
		builtin = config.BuiltinCreateRef
	}
	var actions []string
	for _, name := range sortedKeys(c.cfg.Actions(c.conn)) {
		if c.cfg.Actions(c.conn)[name].Builtin == builtin {
			actions = append(actions, name)
		}
	}
	if len(actions) != 1 {
		p.refuse(ctx, w, c, deny("the vocabulary has %d actions for the %s built-in, not one", len(actions), builtin))
		return
	}
	req := &Request{
		Action: actions[0], Method: http.MethodPost, Path: core.PushPath,
		Repo: ghclient.RefOf(c.run.Subject).Repo, Number: ghclient.RefOf(c.run.Subject).Number,
		Body: map[string]any{"commit": pr.Commit, "branch": pr.Branch, "create": pr.Create},
	}
	c.entry.Action, c.entry.Summary = req.Action, req.Action+": push "+pr.Commit
	switch {
	case !fullSHA.MatchString(pr.Commit):
		p.refuse(ctx, w, c, deny("commit must be a full sha"))
		return
	case pr.Create && pr.Branch == "":
		p.refuse(ctx, w, c, deny("a create-ref push names its branch"))
		return
	case !pr.Create && pr.Branch != "":
		p.refuse(ctx, w, c, deny("pr.push pushes the PR's own branch; it takes no branch"))
		return
	}

	if ref := p.authorize(ctx, c, req, c.cfg.Actions(c.conn)[req.Action]); ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	if _, ok := p.begin(ctx, w, c); !ok {
		return
	}
	if p.d.Pusher == nil {
		p.fail(ctx, w, c, core.AuditFailed, &refusal{status: http.StatusBadGateway, reason: "the push built-in is not running"})
		return
	}
	res, err := p.d.Pusher.Push(ctx, c.run, pr)
	if err != nil {
		ref, refused := fromBuiltin(err)
		out := core.AuditFailed
		if refused {
			out = core.AuditRefused
		}
		p.fail(ctx, w, c, out, ref)
		return
	}
	// run.pushed feeds scopes such as once (!run.pushed).
	if err := p.d.Store.MarkRunPushed(ctx, c.run.ID); err != nil {
		p.d.Log.Error("api-proxy: marking a run pushed", "run", c.run.ID, "err", err)
	}
	// The commit is the subject version the run made, so its own push wakes
	// nothing.
	c.entry.Outcome, c.entry.Status, c.entry.ResponseID, c.entry.Version = core.AuditOK, http.StatusOK, res.Pushed, res.Pushed
	writeJSON(w, http.StatusOK, res)
}
