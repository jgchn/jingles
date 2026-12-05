package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// HostHandler serves the host API, /v1/host/...: lookupToken tells which
// connection a bearer token is, and hostFor is that connection's Host, which
// answers only about it (its Ledger from a Calls, its own subjects, the store
// reads only for the jingles adapter).
func HostHandler(lookupToken func(token string) (conn string, ok bool), hostFor func(conn string) adapter.Host) http.Handler {
	mux := http.NewServeMux()
	hostRoutes(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, ok := "", false
		if tok := rpc.Bearer(r); tok != "" {
			conn, ok = lookupToken(tok)
		}
		var h adapter.Host
		if ok {
			h = hostFor(conn)
		}
		if h == nil {
			rpc.WriteError(w, rpc.ErrUnauthorized)
			return
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), hostKey{}, h)))
	})
}

type hostKey struct{}

// hostRoute serves one Host method over the calling connection's Host.
func hostRoute[Req, Resp any](mux *http.ServeMux, path string, f func(ctx context.Context, h adapter.Host, req *Req) (Resp, error)) {
	mux.HandleFunc("POST "+path, rpc.Handler(func(r *http.Request, req *Req) (Resp, error) {
		return f(r.Context(), r.Context().Value(hostKey{}).(adapter.Host), req)
	}))
}

// ledgerRoute calls one method of an in-flight call's Ledger with the entry
// the adapter sent, keeping what says whose call it is, and answers with the
// entry as the Ledger left it.
func ledgerRoute(mux *http.ServeMux, path string, f func(ctx context.Context, l adapter.Ledger, e *core.AuditEntry) error) {
	hostRoute(mux, path, func(ctx context.Context, h adapter.Host, req *rpc.LedgerRequest) (rpc.EntryResponse, error) {
		l, err := h.Ledger(req.CallID)
		if err != nil {
			return rpc.EntryResponse{}, err
		}
		e := &req.Entry
		if path != rpc.PathLedgerSettle {
			e = l.Entry()
			adoptEntry(e, req.Entry)
		}
		if err := f(ctx, l, e); err != nil {
			return rpc.EntryResponse{}, err
		}
		return rpc.EntryResponse{Entry: *e}, nil
	})
}

func hostRoutes(mux *http.ServeMux) {
	ledgerRoute(mux, rpc.PathLedgerCount, func(ctx context.Context, l adapter.Ledger, _ *core.AuditEntry) error { return l.Count(ctx) })
	ledgerRoute(mux, rpc.PathLedgerPending, func(ctx context.Context, l adapter.Ledger, _ *core.AuditEntry) error { return l.Pending(ctx) })
	ledgerRoute(mux, rpc.PathLedgerUpdate, func(ctx context.Context, l adapter.Ledger, _ *core.AuditEntry) error { return l.Update(ctx) })
	ledgerRoute(mux, rpc.PathLedgerSettle, func(ctx context.Context, l adapter.Ledger, e *core.AuditEntry) error { return l.Settle(ctx, e) })
	hostRoute(mux, rpc.PathVerify, func(ctx context.Context, h adapter.Host, req *adapter.VerifyRequest) (rpc.VerifyResponse, error) {
		ok, err := h.Verify(ctx, *req)
		return rpc.VerifyResponse{OK: ok}, err
	})
	hostRoute(mux, rpc.PathJudge, func(ctx context.Context, h adapter.Host, req *rpc.JudgeRequest) (rpc.JudgeResponse, error) {
		yes, err := h.Judge(ctx, req.RunID, req.Criteria, req.Input)
		return rpc.JudgeResponse{Yes: yes}, err
	})
	hostRoute(mux, rpc.PathGetRun, func(ctx context.Context, h adapter.Host, req *rpc.IDRequest) (rpc.RunResponse, error) {
		run, err := h.GetRun(ctx, req.ID)
		return rpc.RunResponse{Run: run}, err
	})
	hostRoute(mux, rpc.PathMarkRunPushed, func(ctx context.Context, h adapter.Host, req *rpc.IDRequest) (rpc.Empty, error) {
		return rpc.Empty{}, h.MarkRunPushed(ctx, req.ID)
	})
	hostRoute(mux, rpc.PathRunAudit, func(ctx context.Context, h adapter.Host, req *rpc.AuditRequest) (rpc.AuditResponse, error) {
		es, err := h.RunAudit(ctx, req.RunID)
		return rpc.AuditResponse{Entries: es}, err
	})
	hostRoute(mux, rpc.PathSubjectAudit, func(ctx context.Context, h adapter.Host, req *rpc.AuditRequest) (rpc.AuditResponse, error) {
		es, err := h.SubjectAudit(ctx, req.Key, req.Agent, req.Action)
		return rpc.AuditResponse{Entries: es}, err
	})
	hostRoute(mux, rpc.PathAppendAudit, func(ctx context.Context, h adapter.Host, req *rpc.EntryRequest) (rpc.EntryResponse, error) {
		err := h.AppendAudit(ctx, &req.Entry)
		return rpc.EntryResponse{Entry: req.Entry}, err
	})
	hostRoute(mux, rpc.PathSettleAudit, func(ctx context.Context, h adapter.Host, req *rpc.EntryRequest) (rpc.EntryResponse, error) {
		err := h.SettleAudit(ctx, &req.Entry)
		return rpc.EntryResponse{Entry: req.Entry}, err
	})
	hostRoute(mux, rpc.PathGetSubject, func(ctx context.Context, h adapter.Host, req *rpc.SubjectRequest) (rpc.SnapshotResponse, error) {
		snap, err := h.GetSubject(ctx, req.Key)
		if err != nil {
			return rpc.SnapshotResponse{}, err
		}
		if snap == nil {
			return rpc.SnapshotResponse{}, fmt.Errorf("subject %s: %w", req.Key, adapter.ErrNotFound)
		}
		w, err := rpc.Encode(snap)
		return rpc.SnapshotResponse{Snapshot: w}, err
	})
	hostRoute(mux, rpc.PathSubjectLabel, func(ctx context.Context, h adapter.Host, req *rpc.SubjectRequest) (rpc.LabelResponse, error) {
		label, url, err := h.SubjectLabel(ctx, req.Key)
		return rpc.LabelResponse{Label: label, URL: url}, err
	})
	hostRoute(mux, rpc.PathGetRecord, func(ctx context.Context, h adapter.Host, req *rpc.RecordRequest) (rpc.RecordResponse, error) {
		rec, err := h.GetRecord(ctx, req.Collection, req.ID)
		return rpc.RecordResponse{Record: rec}, err
	})
	hostRoute(mux, rpc.PathPutRecord, func(ctx context.Context, h adapter.Host, req *adapter.Record) (rpc.RecordResponse, error) {
		rec, err := h.PutRecord(ctx, *req)
		return rpc.RecordResponse{Record: rec}, err
	})
	hostRoute(mux, rpc.PathDeleteRecord, func(ctx context.Context, h adapter.Host, req *rpc.RecordRequest) (rpc.Empty, error) {
		return rpc.Empty{}, h.DeleteRecord(ctx, req.Collection, req.ID, req.Revision)
	})
	hostRoute(mux, rpc.PathListRecords, func(ctx context.Context, h adapter.Host, req *rpc.RecordRequest) (rpc.RecordsResponse, error) {
		recs, err := h.ListRecords(ctx, req.Collection)
		return rpc.RecordsResponse{Records: recs}, err
	})
	hostRoute(mux, rpc.PathFindRecords, func(ctx context.Context, h adapter.Host, req *rpc.RecordRequest) (rpc.RecordsResponse, error) {
		// Numbers stay json.Number, so an int64 is not rounded through float64.
		dec := json.NewDecoder(bytes.NewReader(req.Value))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return rpc.RecordsResponse{}, fmt.Errorf("%w: value: %v", rpc.ErrBadRequest, err)
		}
		recs, err := h.FindRecords(ctx, req.Collection, req.Field, v)
		return rpc.RecordsResponse{Records: recs}, err
	})
	hostRoute(mux, rpc.PathAlert, func(ctx context.Context, h adapter.Host, req *rpc.AlertRequest) (rpc.Empty, error) {
		return rpc.Empty{}, h.Alert(ctx, req.Kind, req.Text)
	})
	hostRoute(mux, rpc.PathRunsQueued, func(ctx context.Context, h adapter.Host, req *rpc.WindowRequest) (rpc.RunsResponse, error) {
		runs, err := h.RunsQueued(ctx, req.Since, req.Until, req.Agent, req.After, req.Limit)
		return rpc.RunsResponse{Runs: runs}, err
	})
	hostRoute(mux, rpc.PathAuditBetween, func(ctx context.Context, h adapter.Host, req *rpc.WindowRequest) (rpc.AuditResponse, error) {
		es, err := h.AuditBetween(ctx, req.Since, req.Until, req.Agent, req.After, req.AfterSeq, req.Limit)
		return rpc.AuditResponse{Entries: es}, err
	})
}
