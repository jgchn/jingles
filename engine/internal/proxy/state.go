package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Audit names of the state API's calls, which no grant lists: every script agent
// has its own state.
const (
	ActionStateRead  = "state.read"
	ActionStateWrite = "state.write"
)

var (
	headRE = regexp.MustCompile(`^(?:|[0-9a-f]{40}|[0-9a-f]{64})$`)
	// keyRE is a keyed record's name: short, and safe to show in logs and audit.
	keyRE = regexp.MustCompile(`^[A-Za-z0-9_.:/@+-]{1,200}$`)
)

// serveState is the script agents' state API, always the run's agent's own:
//   - GET ?head=<sha> reads its record for the run's subject at that head (default:
//     the run's head); GET ?key=<name> reads its keyed record, which spans subjects.
//   - PUT stores a core.StateRecord: about the run's subject at a head, or, with
//     key, by that name and nothing else.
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
		q := r.URL.Query()
		rec := core.StateRecord{Subject: c.run.Subject, Head: c.run.HeadSHA()}
		if q.Has("head") {
			rec.Head = q.Get("head")
		}
		if q.Has("key") {
			rec = core.StateRecord{Key: q.Get("key")}
		}
		if ref := checkRecord(rec, q.Has("head") && q.Has("key")); ref != nil {
			p.refuse(ctx, w, c, ref)
			return
		}
		var v json.RawMessage
		var err error
		if rec.Key != "" {
			v, rec.At, err = p.d.Store.GetScriptKey(ctx, c.run.Agent, rec.Key)
		} else {
			v, rec.At, err = p.d.Store.GetScriptStateAt(ctx, c.run.Agent, rec.Subject, rec.Head)
		}
		if errors.Is(err, store.ErrNotFound) {
			p.fail(ctx, w, c, core.AuditOK, &refusal{status: http.StatusNotFound, reason: "no such state"})
			return
		}
		if err == nil {
			err = json.Unmarshal(v, &rec.Value)
		}
		if err != nil {
			p.fail(ctx, w, c, core.AuditFailed, &refusal{status: http.StatusInternalServerError, reason: "cannot read the state"})
			return
		}
		c.entry.Outcome, c.entry.Status = core.AuditOK, http.StatusOK
		p.record(ctx, c)
		writeJSON(w, http.StatusOK, rec)
	case http.MethodPut:
		var rec core.StateRecord
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			p.refuse(ctx, w, c, deny("bad state record: want a JSON object of core.StateRecord's fields"))
			return
		}
		keyed := rec.Key != ""
		if !keyed && rec.Subject == (core.SubjectKey{}) {
			rec.Subject = c.run.Subject
		}
		ref := checkRecord(rec, keyed && (rec.Head != "" || rec.Subject != core.SubjectKey{}))
		switch {
		case ref != nil:
		case !keyed && rec.Subject != c.run.Subject:
			ref = deny("state is about this run's subject, %s, not another", c.run.Subject)
		case rec.Value == nil:
			ref = deny("a state record needs a value")
		}
		if ref != nil {
			p.refuse(ctx, w, c, ref)
			return
		}
		b, _ := json.Marshal(rec.Value)
		rec.At = p.d.Clock.Now().UTC()
		c.entry.Body = string(b)
		if err := p.putState(ctx, c.run.Agent, rec, b, rec.At); err != nil {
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

// checkRecord checks a record's address: a full sha for a head, a valid name for
// a key, and never both (mixed).
func checkRecord(rec core.StateRecord, mixed bool) *refusal {
	switch {
	case mixed:
		return deny("a keyed record has no subject or head")
	case rec.Key != "" && !keyRE.MatchString(rec.Key):
		return deny("a key is 1 to 200 letters, digits, and _.:/@+-")
	case rec.Key == "" && !headRE.MatchString(rec.Head):
		return deny("head must be a full sha")
	}
	return nil
}

func (p *Proxy) putState(ctx context.Context, agent string, rec core.StateRecord, value []byte, at time.Time) error {
	if rec.Key != "" {
		return p.d.Store.PutScriptKey(ctx, agent, rec.Key, value, at)
	}
	return p.d.Store.PutScriptState(ctx, agent, rec.Subject, rec.Head, value, at)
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
