package ghapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghconf"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/markers"
)

// serveGitHub handles a REST or GraphQL call: classify it, then read or act.
func (p *API) serveGitHub(ctx context.Context, w http.ResponseWriter, r *http.Request, c *call, graphql bool) {
	if ref := p.prepare(ctx, c); ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	var req *Request
	var g *gqlOp
	var ref *refusal
	if graphql {
		req, g, ref = p.classifyGraphQL(ctx, c, r)
	} else {
		req, ref = p.classifyREST(ctx, c, r)
	}
	if ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	c.entry.Action = req.Action
	c.entry.Summary = summary(req)
	a := c.voc.Actions[req.Action]
	switch {
	case a.Builtin == ghconf.BuiltinPush || a.Builtin == ghconf.BuiltinCreateRef:
		p.refuse(ctx, w, c, deny("%s is a push; ask for it at /%s%s", req.Action, c.conn, ghcore.PushPath))
	case a.IsRead():
		p.read(ctx, w, c, req, a, g)
	default:
		p.act(ctx, w, c, req, a, g)
	}
}

func summary(req *Request) string {
	if req.GraphQL {
		return fmt.Sprintf("%s: GraphQL %s", req.Action, req.Field)
	}
	return fmt.Sprintf("%s: %s %s", req.Action, req.Method, req.Path)
}

// authorize runs the checks every write passes, in order: granted, posting mode,
// subject binding, approval binding, count, and scope. The count holds the run's
// lock until the call ends, so it cannot be raced.
func (p *API) authorize(ctx context.Context, c *call, req *Request, a *ghconf.Action) *refusal {
	e := c.actEntry(req.Action)
	if e == nil {
		return deny("%s is not granted to %s", req.Action, c.run.Agent)
	}
	// Posting modes are per PR (by author, per connection): Python enqueued the issue
	// agents' actions as auto in every mode (issues.py), so an issue run acts.
	author, _ := c.subject["author"].(string)
	if c.own && c.run.Subject.Kind == ghcore.KindPR && c.mode(author) == ghadapter.ModeManual &&
		(a.Builtin != ghconf.BuiltinReviewDelivery || req.Event() == "APPROVE") {
		return deny("%s is in manual posting mode: only a review goes up, as my pending review", c.run.Subject)
	}
	// On the subject's connection a write is bound to the subject unless its own
	// entry says target: repo; a scope's target applies only off it.
	mode := bindSubject
	if s := c.voc.Scopes[e.Scope]; e.Target == adapter.TargetRepo || (!c.own && s != nil && s.Target == adapter.TargetRepo) {
		mode = bindRepo
	}
	if ref := p.bind(ctx, c, req, mode); ref != nil {
		return ref
	}
	if req.Event() == "APPROVE" && !c.own {
		return deny("an approval is bound to the run's subject, which is not on %s", c.conn)
	}
	if req.Event() == "APPROVE" {
		// GitHub binds an approval to commit_id, so a push between this check and
		// the call cannot be approved.
		switch commit := req.CommitID(); {
		case commit == "":
			return deny("an approval must name its commit_id")
		case commit != c.run.Version:
			return deny("an approval's commit_id must be this run's head, %s", c.run.Version)
		case c.snap.Version() != c.run.Version:
			return notNow("the head moved to %s since this run started at %s", c.snap.Version(), c.run.Version)
		}
	}
	if err := c.log.Count(ctx); err != nil {
		return deny("%v", err)
	}
	if e.Scope != "" {
		if err := p.checkScope(ctx, c, req, e.Scope); err != nil {
			return deny("%v", err)
		}
	}
	return nil
}

// act carries out a write: idempotency, the pending audit entry, markers, then
// GitHub or the review built-in.
func (p *API) act(ctx context.Context, w http.ResponseWriter, c *call, req *Request, a *ghconf.Action, g *gqlOp) {
	if ref := p.authorize(ctx, c, req, a); ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	// A create that carries text is deduped, and settled by its marker when its
	// outcome is unknown. Edits are stripped and marked too, but repeat harmlessly.
	create := req.GraphQL || req.Method == http.MethodPost
	posts := create && len(a.BodyFields) > 0
	norm, err := stripped(req.Body, a.BodyFields)
	if err != nil {
		p.refuse(ctx, w, c, deny("%v", err))
		return
	}
	c.entry.Body = canonical(norm)
	if posts {
		dup, err := p.alreadyPosted(ctx, c, req.Action, c.entry.Body)
		if err != nil {
			p.refuse(ctx, w, c, notNow("cannot tell whether this was posted already: %v", err))
			return
		}
		if dup {
			p.refuse(ctx, w, c, deny("%s already posted this on %s at this head", c.run.Agent, c.run.Subject))
			return
		}
	}
	m, ok := p.begin(ctx, w, c)
	if !ok {
		return
	}
	if len(a.BodyFields) > 0 {
		var placed bool
		if req.Body, placed, err = marked(req.Body, a.BodyFields, m, create); err != nil {
			p.fail(ctx, w, c, core.AuditFailed, deny("%v", err))
			return
		}
		if placed {
			c.entry.Marker = m.String()
		}
		// The marker is on record before anything is sent, so an unknown outcome
		// can always be settled by looking for it.
		if err := c.log.Update(ctx); err != nil {
			p.fail(ctx, w, c, core.AuditFailed, &refusal{status: http.StatusInternalServerError, reason: "cannot record the call"})
			return
		}
	}
	if a.Builtin == ghconf.BuiltinReviewDelivery {
		p.deliver(ctx, w, c, req, m)
		return
	}
	var resp *ghcore.Response
	if req.GraphQL {
		resp, err = p.d.GitHub.GraphQL(ctx, ghcore.GraphQLRequest{
			Token: ghcore.TokenWrite, Query: g.mutationDocument(), Variables: map[string]any{"input": req.Body},
		})
	} else {
		var body []byte
		if len(req.Body) > 0 {
			body, _ = json.Marshal(req.Body)
		}
		resp, err = p.d.GitHub.REST(ctx, ghcore.RESTRequest{
			Token: ghcore.TokenWrite, Method: req.Method, Path: req.Path, Body: body, // classification refused a query
		})
	}
	p.settle(ctx, w, c, resp, err, posts, req.GraphQL)
}

// begin appends the pending entry, whose seq numbers the marker.
func (p *API) begin(ctx context.Context, w http.ResponseWriter, c *call) (markers.Marker, bool) {
	if err := c.log.Pending(ctx); err != nil {
		// Nothing was sent, so the core may record it as failed if it can.
		p.fail(ctx, w, c, core.AuditFailed, &refusal{status: http.StatusInternalServerError, reason: "cannot record the call"})
		return markers.Marker{}, false
	}
	return markers.Marker{Agent: c.run.Agent, Run: c.run.ID, Call: c.entry.Seq, SHA: c.run.Version}, true
}

func withQuery(req *Request) string {
	if len(req.Query) == 0 {
		return req.Path
	}
	return req.Path + "?" + req.Query.Encode()
}

// outcome sorts GitHub's answer: no answer or a 5xx may have landed.
func outcome(resp *ghcore.Response, err error, graphql bool) (core.AuditOutcome, string) {
	switch {
	case err != nil:
		return core.AuditUnknown, "GitHub did not answer: " + err.Error()
	case resp.Status >= 500:
		return core.AuditUnknown, fmt.Sprintf("GitHub answered HTTP %d", resp.Status)
	case resp.Status >= 400:
		return core.AuditFailed, fmt.Sprintf("GitHub answered HTTP %d", resp.Status)
	}
	if graphql {
		doc, _ := rpc.DecodeJSON(resp.Body)
		m, _ := doc.(map[string]any)
		if msg := graphQLError(m); msg != "" {
			return core.AuditFailed, "GraphQL: " + msg
		}
	}
	return core.AuditOK, ""
}

// settle records what became of a forwarded write and answers the agent with
// GitHub's response. A post whose outcome is unknown is looked for by its marker
// first: found means it landed, and the agent gets what was created.
func (p *API) settle(ctx context.Context, w http.ResponseWriter, c *call, resp *ghcore.Response, err error, posts, graphql bool) {
	c.entry.Outcome, c.entry.Reason = outcome(resp, err, graphql)
	if resp != nil {
		c.entry.Status = resp.Status
		c.entry.ResponseID, c.entry.ResponseURL = created(resp.Body)
	}
	// Off the subject's connection there is no subject to look for it on.
	if c.entry.Outcome == core.AuditUnknown && posts && c.entry.Marker != "" && c.own {
		found, ferr := p.findMarker(ctx, c.run, c.cn.Owner, c.entry.Marker)
		switch {
		case ferr != nil:
			c.entry.Reason += "; cannot look for its marker yet: " + ferr.Error()
		case found != nil:
			c.entry.Outcome, c.entry.Reason = core.AuditOK, "landed despite: "+c.entry.Reason
			c.entry.ResponseID, c.entry.ResponseURL = itemID(found)
			b, _ := json.Marshal(found)
			writeResponse(w, c, &ghcore.Response{Status: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}}, Body: b})
			return
		case onSubject(c.entry.Path, ghclient.RefOf(c.run.Subject).Number):
			c.entry.Outcome = core.AuditFailed
			c.entry.Reason += "; its marker is not on the subject, so it did not land"
		}
	}
	if resp == nil {
		writeJSON(w, http.StatusBadGateway, core.Refusal{Refused: c.entry.Reason, Action: c.entry.Action})
		return
	}
	writeResponse(w, c, resp)
}

// created reads the id and html_url of what a REST create returned.
func created(body []byte) (string, string) {
	v, err := rpc.DecodeJSON(body)
	if err != nil {
		return "", ""
	}
	m, _ := v.(map[string]any)
	return itemID(m)
}

func itemID(m map[string]any) (string, string) {
	var id string
	switch x := m["id"].(type) {
	case int64:
		id = strconv.FormatInt(x, 10)
	case string:
		id = x
	}
	u, _ := m["html_url"].(string)
	return id, u
}

// deliver hands a review to the review-delivery built-in.
func (p *API) deliver(ctx context.Context, w http.ResponseWriter, c *call, req *Request, m markers.Marker) {
	if p.d.Reviews == nil {
		p.fail(ctx, w, c, core.AuditFailed, &refusal{status: http.StatusBadGateway, reason: "review delivery is not running"})
		return
	}
	author, _ := c.subject["author"].(string)
	resp, err := p.d.Reviews.Deliver(ctx, Delivery{Run: c.run, Mode: c.mode(author), Request: req, Marker: m})
	if err != nil {
		ref, refused := fromBuiltin(err)
		out := core.AuditFailed
		if refused {
			out = core.AuditRefused
		}
		p.fail(ctx, w, c, out, ref)
		return
	}
	c.entry.Outcome, c.entry.Reason = outcome(resp, nil, false)
	c.entry.Status = resp.Status
	c.entry.ResponseID, c.entry.ResponseURL = created(resp.Body)
	writeResponse(w, c, resp)
}

// read forwards a read with the read token, or a public read with the public one.
// A read is bound to the run's subject unless its grant entry has target: repo; a
// public read to a repo outside the watched ones; a GraphQL repository read to a
// watched repo. Only a REST read whose entry has target: repo may name no repo
// (/user/teams, say). Off the subject's connection a read needs target: repo, and
// reaches only the connection's repos. A read entry's max counts as an act:
// entry's does.
func (p *API) read(ctx context.Context, w http.ResponseWriter, c *call, req *Request, a *ghconf.Action, g *gqlOp) {
	e := c.readEntry(req.Action)
	if e == nil {
		p.refuse(ctx, w, c, deny("%s is not granted to %s", req.Action, c.run.Agent))
		return
	}
	token := ghcore.TokenRead
	var ref *refusal
	switch {
	case !c.own:
		if e.Target != adapter.TargetRepo {
			ref = deny("%s is off the subject's connection, so its grant entry needs target: repo", req.Action)
		} else {
			ref = p.bind(ctx, c, req, bindRepo)
		}
	case req.Repo == "":
		if req.GraphQL || e.Target != adapter.TargetRepo {
			ref = deny("%s names no repo; only a REST read whose grant entry has target: repo may", req.Action)
		}
	case a.Token == ghconf.TokenPublic:
		token = ghcore.TokenPublic
		if watched(c.cn.Repos, req.Repo) {
			ref = deny("%s reads only repos outside the watched ones", req.Action)
		}
	case req.GraphQL && req.Field == "repository":
		if !watched(c.cn.Repos, req.Repo) {
			ref = deny("%s reads only the watched repos", req.Action)
		}
	case e.Target == adapter.TargetRepo:
		ref = p.bind(ctx, c, req, bindRepo)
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
	var resp *ghcore.Response
	var err error
	if req.GraphQL {
		resp, err = p.d.GitHub.GraphQL(ctx, ghcore.GraphQLRequest{Token: token, Query: g.query, Variables: g.vars})
	} else {
		resp, err = p.d.GitHub.REST(ctx, ghcore.RESTRequest{
			Token: token, Method: http.MethodGet, Path: withQuery(req), Header: acceptHeader(c),
		})
		if err == nil && len(a.RedirectHosts) > 0 {
			var ref *refusal
			if resp, ref, err = p.followRedirect(ctx, resp, a); ref != nil {
				p.fail(ctx, w, c, core.AuditFailed, ref)
				return
			}
		}
	}
	if err == nil {
		if ref := capBody(resp, a.KeepsTail()); ref != nil {
			p.fail(ctx, w, c, core.AuditFailed, ref)
			return
		}
	}
	c.entry.Outcome, c.entry.Reason = outcome(resp, err, req.GraphQL)
	if resp != nil {
		c.entry.Status = resp.Status
	}
	if resp == nil {
		writeJSON(w, http.StatusBadGateway, core.Refusal{Refused: c.entry.Reason, Action: c.entry.Action})
		return
	}
	writeResponse(w, c, resp)
}
