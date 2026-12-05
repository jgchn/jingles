package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// host is adapter.Host over the controller's host API.
type host struct{ c rpc.Caller }

// NewHost is the Host of the controller at url, which knows the connection by
// token; hc nil means http.DefaultClient.
func NewHost(url, token string, hc *http.Client) adapter.Host {
	return &host{c: rpc.Caller{URL: url, Token: token, HTTP: hc}}
}

var _ adapter.Host = (*host)(nil)

func (h *host) call(ctx context.Context, path string, in, out any) error {
	return h.c.Call(ctx, path, nil, in, out)
}

// Ledger is the Ledger of the in-flight call callID. Its entry lives here; each
// method sends it and takes back what the controller's Ledger left in it.
func (h *host) Ledger(callID string) (adapter.Ledger, error) {
	return &ledger{h: h, id: callID}, nil
}

type ledger struct {
	h     *host
	id    string
	entry core.AuditEntry
}

func (l *ledger) Entry() *core.AuditEntry { return &l.entry }

func (l *ledger) send(ctx context.Context, path string, e *core.AuditEntry) error {
	var resp rpc.EntryResponse
	if err := l.h.call(ctx, path, rpc.LedgerRequest{CallID: l.id, Entry: *e}, &resp); err != nil {
		return err
	}
	*e = resp.Entry
	return nil
}

func (l *ledger) Count(ctx context.Context) error { return l.send(ctx, rpc.PathLedgerCount, &l.entry) }
func (l *ledger) Pending(ctx context.Context) error {
	return l.send(ctx, rpc.PathLedgerPending, &l.entry)
}
func (l *ledger) Update(ctx context.Context) error {
	return l.send(ctx, rpc.PathLedgerUpdate, &l.entry)
}
func (l *ledger) Settle(ctx context.Context, e *core.AuditEntry) error {
	return l.send(ctx, rpc.PathLedgerSettle, e)
}

func (h *host) Verify(ctx context.Context, req adapter.VerifyRequest) (bool, error) {
	var resp rpc.VerifyResponse
	err := h.call(ctx, rpc.PathVerify, req, &resp)
	return resp.OK, err
}

func (h *host) Judge(ctx context.Context, runID int64, criteria string, input []string) (bool, error) {
	var resp rpc.JudgeResponse
	err := h.call(ctx, rpc.PathJudge, rpc.JudgeRequest{RunID: runID, Criteria: criteria, Input: input}, &resp)
	return resp.Yes, err
}

func (h *host) GetRun(ctx context.Context, id int64) (*core.Run, error) {
	var resp rpc.RunResponse
	if err := h.call(ctx, rpc.PathGetRun, rpc.IDRequest{ID: id}, &resp); err != nil {
		return nil, err
	}
	return resp.Run, nil
}

func (h *host) audit(ctx context.Context, path string, req rpc.AuditRequest) ([]*core.AuditEntry, error) {
	var resp rpc.AuditResponse
	if err := h.call(ctx, path, req, &resp); err != nil {
		return nil, err
	}
	return resp.Entries, nil
}

func (h *host) RunAudit(ctx context.Context, runID int64) ([]*core.AuditEntry, error) {
	return h.audit(ctx, rpc.PathRunAudit, rpc.AuditRequest{RunID: runID})
}

func (h *host) SubjectAudit(ctx context.Context, key core.SubjectKey, agent, action string) ([]*core.AuditEntry, error) {
	return h.audit(ctx, rpc.PathSubjectAudit, rpc.AuditRequest{Key: key, Agent: agent, Action: action})
}

func (h *host) writeEntry(ctx context.Context, path string, e *core.AuditEntry) error {
	var resp rpc.EntryResponse
	if err := h.call(ctx, path, rpc.EntryRequest{Entry: *e}, &resp); err != nil {
		return err
	}
	*e = resp.Entry
	return nil
}

func (h *host) AppendAudit(ctx context.Context, e *core.AuditEntry) error {
	return h.writeEntry(ctx, rpc.PathAppendAudit, e)
}

func (h *host) SettleAudit(ctx context.Context, e *core.AuditEntry) error {
	return h.writeEntry(ctx, rpc.PathSettleAudit, e)
}

func (h *host) MarkRunPushed(ctx context.Context, id int64) error {
	return h.call(ctx, rpc.PathMarkRunPushed, rpc.IDRequest{ID: id}, nil)
}

// GetSubject is the stored snapshot as the adapter's own type when it has one.
func (h *host) GetSubject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error) {
	var resp rpc.SnapshotResponse
	if err := h.call(ctx, rpc.PathGetSubject, rpc.SubjectRequest{Key: key}, &resp); err != nil {
		return nil, err
	}
	return rpc.Local(resp.Snapshot)
}

func (h *host) SubjectLabel(ctx context.Context, key core.SubjectKey) (string, string, error) {
	var resp rpc.LabelResponse
	err := h.call(ctx, rpc.PathSubjectLabel, rpc.SubjectRequest{Key: key}, &resp)
	return resp.Label, resp.URL, err
}

func (h *host) GetRecord(ctx context.Context, collection, id string) (adapter.Record, error) {
	var resp rpc.RecordResponse
	err := h.call(ctx, rpc.PathGetRecord, rpc.RecordRequest{Collection: collection, ID: id}, &resp)
	return resp.Record, err
}

func (h *host) PutRecord(ctx context.Context, r adapter.Record) (adapter.Record, error) {
	var resp rpc.RecordResponse
	err := h.call(ctx, rpc.PathPutRecord, r, &resp)
	return resp.Record, err
}

func (h *host) DeleteRecord(ctx context.Context, collection, id string, revision int64) error {
	return h.call(ctx, rpc.PathDeleteRecord, rpc.RecordRequest{Collection: collection, ID: id, Revision: revision}, nil)
}

func (h *host) ListRecords(ctx context.Context, collection string) ([]adapter.Record, error) {
	var resp rpc.RecordsResponse
	err := h.call(ctx, rpc.PathListRecords, rpc.RecordRequest{Collection: collection}, &resp)
	return resp.Records, err
}

func (h *host) FindRecords(ctx context.Context, collection, field string, value any) ([]adapter.Record, error) {
	v, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var resp rpc.RecordsResponse
	err = h.call(ctx, rpc.PathFindRecords, rpc.RecordRequest{Collection: collection, Field: field, Value: v}, &resp)
	return resp.Records, err
}

func (h *host) Alert(ctx context.Context, kind, text string) error {
	return h.call(ctx, rpc.PathAlert, rpc.AlertRequest{Kind: kind, Text: text}, nil)
}

func (h *host) RunsQueued(ctx context.Context, since, until time.Time, agent string, after int64, limit int) ([]*core.Run, error) {
	var resp rpc.RunsResponse
	err := h.call(ctx, rpc.PathRunsQueued, rpc.WindowRequest{Since: since, Until: until, Agent: agent, After: after, Limit: limit}, &resp)
	return resp.Runs, err
}

func (h *host) AuditBetween(ctx context.Context, since, until time.Time, agent string, afterRun int64, afterSeq, limit int) ([]*core.AuditEntry, error) {
	var resp rpc.AuditResponse
	err := h.call(ctx, rpc.PathAuditBetween, rpc.WindowRequest{Since: since, Until: until, Agent: agent, After: afterRun, AfterSeq: afterSeq, Limit: limit}, &resp)
	return resp.Entries, err
}
