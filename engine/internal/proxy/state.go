package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Audit names of the state API's calls, which no grant lists: every script agent
// has its own state.
const (
	ActionStateRead  = "state.read"
	ActionStateWrite = "state.write"
)

var headRE = regexp.MustCompile(`^(?:|[0-9a-f]{40}|[0-9a-f]{64})$`)

// serveState is the script agents' state API: GET ?head=<sha> reads the run's
// agent's record for the run's subject at that head (default: the run's head), and
// PUT stores a core.StateRecord, which must be about the run's subject.
func (p *Proxy) serveState(ctx context.Context, w http.ResponseWriter, r *http.Request, c *call) {
	c.entry.Action = ActionStateRead
	if r.Method == http.MethodPut {
		c.entry.Action = ActionStateWrite
	}
	if ref := p.scriptOnly(c); ref != nil {
		p.refuse(ctx, w, c, ref)
		return
	}
	switch r.Method {
	case http.MethodGet:
		head := c.run.HeadSHA
		if r.URL.Query().Has("head") {
			head = r.URL.Query().Get("head")
		}
		if !headRE.MatchString(head) {
			p.refuse(ctx, w, c, deny("head must be a full sha"))
			return
		}
		v, at, err := p.d.Store.GetScriptStateAt(ctx, c.run.Agent, c.run.Subject, head)
		if errors.Is(err, store.ErrNotFound) {
			p.fail(ctx, w, c, core.AuditOK, &refusal{status: http.StatusNotFound, reason: "no state for this subject at this head"})
			return
		}
		var value map[string]any
		if err == nil {
			err = json.Unmarshal(v, &value)
		}
		if err != nil {
			p.fail(ctx, w, c, core.AuditFailed, &refusal{status: http.StatusInternalServerError, reason: "cannot read the state"})
			return
		}
		c.entry.Outcome, c.entry.Status = core.AuditOK, http.StatusOK
		p.record(ctx, c)
		writeJSON(w, http.StatusOK, core.StateRecord{Subject: c.run.Subject, Head: head, Value: value, At: at})
	case http.MethodPut:
		var rec core.StateRecord
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			p.refuse(ctx, w, c, deny("bad state record: %v", err))
			return
		}
		if rec.Subject == (core.SubjectKey{}) {
			rec.Subject = c.run.Subject
		}
		switch {
		case rec.Subject != c.run.Subject:
			p.refuse(ctx, w, c, deny("state is about this run's subject, %s, not %s", c.run.Subject, rec.Subject))
			return
		case !headRE.MatchString(rec.Head):
			p.refuse(ctx, w, c, deny("head must be a full sha"))
			return
		case rec.Value == nil:
			p.refuse(ctx, w, c, deny("a state record needs a value"))
			return
		}
		b, _ := json.Marshal(rec.Value)
		rec.At = p.d.Clock.Now().UTC()
		c.entry.Body = string(b)
		if err := p.d.Store.PutScriptState(ctx, c.run.Agent, rec.Subject, rec.Head, b, rec.At); err != nil {
			p.fail(ctx, w, c, core.AuditFailed, &refusal{status: http.StatusInternalServerError, reason: "cannot store the state"})
			return
		}
		c.entry.Outcome, c.entry.Status = core.AuditOK, http.StatusOK
		p.record(ctx, c)
		writeJSON(w, http.StatusOK, rec)
	default:
		p.refuse(ctx, w, c, deny("the state API takes GET and PUT"))
	}
}

// scriptOnly refuses the state API to agents that are not runtime: script in the
// run's pinned agents ConfigMap, or have no grant.
func (p *Proxy) scriptOnly(c *call) *refusal {
	if c.cfg.Agents[c.run.Agent] == nil {
		return deny("agent %s has no grant", c.run.Agent)
	}
	if p.d.AgentSets == nil {
		return deny("the state API cannot tell which agents are scripts")
	}
	set, err := p.d.AgentSets(c.run.AgentsConfigMap)
	if err != nil {
		return deny("agents ConfigMap %s: %v", c.run.AgentsConfigMap, err)
	}
	if a := set.Agents[c.run.Agent]; a == nil || a.Runtime != core.RuntimeScript {
		return deny("the state API is for runtime: script agents; %s is not one", c.run.Agent)
	}
	return nil
}
