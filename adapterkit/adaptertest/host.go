package adaptertest

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// Host is an in-memory adapter.Host for adapters' tests: runs, audit, subjects,
// and records in maps, alerts in a list. Verify and Judge answer with their
// funcs (no when nil), and Ledgers finds an in-flight call's Ledger (none when
// nil). It is safe for concurrent use.
type Host struct {
	Verifier func(adapter.VerifyRequest) (bool, error)
	Judger   func(runID int64, criteria string, input []string) (bool, error)
	Ledgers  func(callID string) (adapter.Ledger, error)

	mu       sync.Mutex
	runs     map[int64]*core.Run
	audit    []*core.AuditEntry
	subjects map[core.SubjectKey]core.Snapshot
	records  map[[2]string]adapter.Record
	alerts   []string
}

var _ adapter.Host = (*Host)(nil)

// NewHost is an empty Host.
func NewHost() *Host {
	return &Host{runs: map[int64]*core.Run{}, subjects: map[core.SubjectKey]core.Snapshot{}, records: map[[2]string]adapter.Record{}}
}

// AddRun stores run, and AddSubject snap, for the adapter to read.
func (h *Host) AddRun(run *core.Run) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := *run
	h.runs[run.ID] = &r
}

func (h *Host) AddSubject(snap core.Snapshot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subjects[snap.Key()] = snap
}

// Alerts are the alerts the adapter sent, as "kind: text".
func (h *Host) Alerts() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.alerts)
}

// Audit is every entry written, in order.
func (h *Host) Audit() []core.AuditEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]core.AuditEntry, len(h.audit))
	for i, e := range h.audit {
		out[i] = *e
	}
	return out
}

func (h *Host) Ledger(callID string) (adapter.Ledger, error) {
	if h.Ledgers == nil {
		return nil, fmt.Errorf("call %s: %w", callID, adapter.ErrNotFound)
	}
	return h.Ledgers(callID)
}

func (h *Host) Verify(_ context.Context, req adapter.VerifyRequest) (bool, error) {
	if h.Verifier == nil {
		return false, nil
	}
	return h.Verifier(req)
}

func (h *Host) Judge(_ context.Context, runID int64, criteria string, input []string) (bool, error) {
	if h.Judger == nil {
		return false, nil
	}
	return h.Judger(runID, criteria, input)
}

func (h *Host) GetRun(_ context.Context, id int64) (*core.Run, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.runs[id]
	if !ok {
		return nil, fmt.Errorf("run %d: %w", id, adapter.ErrNotFound)
	}
	out := *r
	return &out, nil
}

func (h *Host) MarkRunPushed(_ context.Context, id int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.runs[id]
	if !ok {
		return fmt.Errorf("run %d: %w", id, adapter.ErrNotFound)
	}
	r.Pushed = true
	return nil
}

func (h *Host) entries(keep func(*core.AuditEntry) bool) []*core.AuditEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []*core.AuditEntry{}
	for _, e := range h.audit {
		if keep(e) {
			c := *e
			out = append(out, &c)
		}
	}
	return out
}

func (h *Host) RunAudit(_ context.Context, runID int64) ([]*core.AuditEntry, error) {
	return h.entries(func(e *core.AuditEntry) bool { return e.RunID == runID }), nil
}

func (h *Host) SubjectAudit(_ context.Context, key core.SubjectKey, agent, action string) ([]*core.AuditEntry, error) {
	return h.entries(func(e *core.AuditEntry) bool {
		return e.Subject == key && (agent == "" || e.Agent == agent) && (action == "" || e.Action == action)
	}), nil
}

// AppendAudit numbers e after the run's other entries.
func (h *Host) AppendAudit(_ context.Context, e *core.AuditEntry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	e.Seq = 1
	for _, o := range h.audit {
		if o.RunID == e.RunID && o.Seq >= e.Seq {
			e.Seq = o.Seq + 1
		}
	}
	c := *e
	h.audit = append(h.audit, &c)
	return nil
}

func (h *Host) SettleAudit(_ context.Context, e *core.AuditEntry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, o := range h.audit {
		if o.RunID == e.RunID && o.Seq == e.Seq {
			*o = *e
			return nil
		}
	}
	return fmt.Errorf("audit entry %d/%d: %w", e.RunID, e.Seq, adapter.ErrNotFound)
}

func (h *Host) GetSubject(_ context.Context, key core.SubjectKey) (core.Snapshot, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.subjects[key]
	if !ok {
		return nil, fmt.Errorf("subject %s: %w", key, adapter.ErrNotFound)
	}
	return s, nil
}

func (h *Host) SubjectLabel(ctx context.Context, key core.SubjectKey) (string, string, error) {
	s, err := h.GetSubject(ctx, key)
	if err != nil {
		return "", "", err
	}
	return s.Label(), s.URL(), nil
}

func (h *Host) GetRecord(_ context.Context, collection, id string) (adapter.Record, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.records[[2]string{collection, id}]
	if !ok {
		return adapter.Record{}, fmt.Errorf("record %s/%s: %w", collection, id, adapter.ErrNotFound)
	}
	return r, nil
}

func (h *Host) PutRecord(_ context.Context, r adapter.Record) (adapter.Record, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := [2]string{r.Collection, r.ID}
	if h.records[k].Revision != r.Revision {
		return adapter.Record{}, fmt.Errorf("record %s/%s: %w", r.Collection, r.ID, adapter.ErrConflict)
	}
	r.Revision++
	h.records[k] = r
	return r, nil
}

func (h *Host) DeleteRecord(_ context.Context, collection, id string, revision int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := [2]string{collection, id}
	r, ok := h.records[k]
	if ok && r.Revision != revision {
		return fmt.Errorf("record %s/%s: %w", collection, id, adapter.ErrConflict)
	}
	delete(h.records, k)
	return nil
}

func (h *Host) ListRecords(_ context.Context, collection string) ([]adapter.Record, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []adapter.Record{}
	for k, r := range h.records {
		if k[0] == collection {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b adapter.Record) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// FindRecords compares field and value as JSON decodes them, numbers as float64.
func (h *Host) FindRecords(ctx context.Context, collection, field string, value any) ([]adapter.Record, error) {
	if !adapter.ValidRecordField(field) {
		return nil, fmt.Errorf("record field %q", field)
	}
	want, err := jsonValue(value)
	if err != nil {
		return nil, err
	}
	all, _ := h.ListRecords(ctx, collection)
	out := []adapter.Record{}
	for _, r := range all {
		var v map[string]any
		if json.Unmarshal(r.Value, &v) == nil && v[field] != nil && reflect.DeepEqual(v[field], want) {
			out = append(out, r)
		}
	}
	return out, nil
}

func jsonValue(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = json.Unmarshal(b, &out)
	return out, err
}

func (h *Host) Alert(_ context.Context, kind, text string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.alerts = append(h.alerts, kind+": "+text)
	return nil
}

func (h *Host) RunsQueued(_ context.Context, since, until time.Time, agent string, after int64, limit int) ([]*core.Run, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []*core.Run{}
	for _, r := range h.runs {
		if !r.CreatedAt.Before(since) && r.CreatedAt.Before(until) && (agent == "" || r.Agent == agent) && r.ID > after {
			c := *r
			out = append(out, &c)
		}
	}
	slices.SortFunc(out, func(a, b *core.Run) int { return cmp.Compare(a.ID, b.ID) })
	return out[:min(len(out), limit)], nil
}

func (h *Host) AuditBetween(_ context.Context, since, until time.Time, agent string, afterRun int64, afterSeq, limit int) ([]*core.AuditEntry, error) {
	out := h.entries(func(e *core.AuditEntry) bool {
		return !e.At.Before(since) && e.At.Before(until) && (agent == "" || e.Agent == agent) &&
			(e.RunID > afterRun || e.RunID == afterRun && e.Seq > afterSeq)
	})
	return out[:min(len(out), limit)], nil
}

// Ledger is a controller's Ledger for one call, over a Host's audit: Pending
// appends its entry, Update and Settle write it again. CountErr, when set, is
// what Count refuses with. Calls records each method called, in order.
type Ledger struct {
	Host     adapter.Runs
	E        core.AuditEntry
	CountErr error

	mu    sync.Mutex
	calls []string
}

var _ adapter.Ledger = (*Ledger)(nil)

func (l *Ledger) record(name string) {
	l.mu.Lock()
	l.calls = append(l.calls, name)
	l.mu.Unlock()
}

// Calls lists the methods called so far.
func (l *Ledger) Calls() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

func (l *Ledger) Entry() *core.AuditEntry { return &l.E }

func (l *Ledger) Count(context.Context) error {
	l.record("count")
	return l.CountErr
}

func (l *Ledger) Pending(ctx context.Context) error {
	l.record("pending")
	l.E.Outcome = core.AuditPending
	return l.Host.AppendAudit(ctx, &l.E)
}

func (l *Ledger) Update(ctx context.Context) error {
	l.record("update")
	return l.Host.SettleAudit(ctx, &l.E)
}

func (l *Ledger) Settle(ctx context.Context, e *core.AuditEntry) error {
	l.record("settle")
	return l.Host.SettleAudit(ctx, e)
}
