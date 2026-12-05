package host

import (
	"context"
	"errors"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// ReadsOnly is the Host of a connection that asks the controller only to read
// the store (the jingles connection): every other method is refused.
type ReadsOnly struct {
	StoreReads
}

var _ adapter.Host = ReadsOnly{}

var errReadsOnly = errors.New("this connection may only read the engine's store")

func (ReadsOnly) Ledger(string) (adapter.Ledger, error) { return nil, errReadsOnly }
func (ReadsOnly) Verify(context.Context, adapter.VerifyRequest) (bool, error) {
	return false, errReadsOnly
}
func (ReadsOnly) Judge(context.Context, int64, string, []string) (bool, error) {
	return false, errReadsOnly
}
func (ReadsOnly) GetRun(context.Context, int64) (*core.Run, error) { return nil, errReadsOnly }
func (ReadsOnly) RunAudit(context.Context, int64) ([]*core.AuditEntry, error) {
	return nil, errReadsOnly
}
func (ReadsOnly) SubjectAudit(context.Context, core.SubjectKey, string, string) ([]*core.AuditEntry, error) {
	return nil, errReadsOnly
}
func (ReadsOnly) AppendAudit(context.Context, *core.AuditEntry) error { return errReadsOnly }
func (ReadsOnly) SettleAudit(context.Context, *core.AuditEntry) error { return errReadsOnly }
func (ReadsOnly) MarkRunPushed(context.Context, int64) error          { return errReadsOnly }
func (ReadsOnly) GetSubject(context.Context, core.SubjectKey) (core.Snapshot, error) {
	return nil, errReadsOnly
}
func (ReadsOnly) GetRecord(context.Context, string, string) (adapter.Record, error) {
	return adapter.Record{}, errReadsOnly
}
func (ReadsOnly) PutRecord(context.Context, adapter.Record) (adapter.Record, error) {
	return adapter.Record{}, errReadsOnly
}
func (ReadsOnly) DeleteRecord(context.Context, string, string, int64) error { return errReadsOnly }
func (ReadsOnly) ListRecords(context.Context, string) ([]adapter.Record, error) {
	return nil, errReadsOnly
}
func (ReadsOnly) Alert(context.Context, string, string) error { return errReadsOnly }
