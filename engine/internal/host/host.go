// Package host is the controller's adapter.Host: what an adapter may ask of
// the controller, answered over the store, the verifier, the LLM judge with the
// agents ConfigMap a run pinned, and the alerts. An adapter the controller
// opens in its own process gets a Host on its Connection; the host API serves
// the same Host to adapter pods, so nothing here assumes the caller shares the
// process.
//
// Each Host answers only about its own connection:
//
//   - its subjects are those whose origin is the connection;
//   - its audit entries are those at a path under /<connection>, which is how
//     api-proxy records every call it routes there, and how an adapter records
//     its own writes (GitHub's end actions);
//   - its runs are those on its subjects, those whose agent has a grant on it
//     (a run on another connection's subject may call it), and those with an
//     audit entry of its own;
//   - its records are its own, and a verify script mounts only a source under
//     the connection's DataDir;
//   - the store reads (adapter.StoreReader) answer only a connection whose
//     adapter reported the store among its Info.HostReads, which may also read
//     any subject; they carry no token hash or request body, and no run does.
//
// What is not the connection's is not found.
package host

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Judge is one LLM call with no tools: does input meet criteria? llm.Judge is
// one.
type Judge interface {
	Judge(ctx context.Context, criteria string, input []string) (bool, error)
}

// Deps is what the Hosts answer from. Zero fields leave what they serve
// refused with an error.
type Deps struct {
	Store *store.Store
	// Config is the current config.yaml, for the grants that make a run a
	// connection's.
	Config   func() *config.Config
	Verifier adapter.Verifier
	Judge    Judge
	// AgentSets returns the agents ConfigMap a run pinned, by name.
	AgentSets func(configMap string) (*agentfile.Set, error)
	// Alerts sends an alert, rate limited (alert.Limited's Send).
	Alerts func(ctx context.Context, a core.Alert) error
	// Ledgers finds the Ledger of a connection's in-flight API call, for the host
	// API; nil finds none, as in the controller's process, where a call carries
	// its own.
	Ledgers func(conn, callID string) (adapter.Ledger, error)
	// DataDir is cluster.data_dir, under which each connection has its DataDir.
	DataDir string
	// Reads are the Host reads beyond its own data that connection conn's
	// adapter reported (Info.HostReads, adapter.HostReadStore); nil grants
	// none. RegistryReads is the controller's.
	Reads func(conn string) []string
}

// RegistryReads are the Reads each connection's adapter reported to reg, the
// connection's adapter as config says.
func RegistryReads(reg *engadapter.Registry, cfg func() *config.Config) func(conn string) []string {
	return func(conn string) []string {
		info, _ := reg.Info(cfg().Adapters()[conn])
		return info.HostReads
	}
}

// Hosts makes one Host per connection, so a Connection carries the same Host
// each time it is built.
type Hosts struct {
	d  Deps
	mu sync.Mutex
	m  map[string]*Host
}

// New is the Hosts over d.
func New(d Deps) *Hosts { return &Hosts{d: d, m: map[string]*Host{}} }

// For is connection conn's Host.
func (hs *Hosts) For(conn string) *Host {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	h := hs.m[conn]
	if h == nil {
		h = &Host{d: &hs.d, conn: conn}
		hs.m[conn] = h
	}
	return h
}

// Connection is c with its Host, its DataDir, and the runs' directory filled in.
func (hs *Hosts) Connection(c adapter.Connection) adapter.Connection {
	c.Host = hs.For(c.Name)
	c.DataDir = DataDir(hs.d.DataDir, c.Name)
	c.RunsDir = k8s.RunsDir(hs.d.DataDir)
	return c
}

// DataDir is connection conn's own directory under the controller's data dir.
func DataDir(dataDir, conn string) string { return filepath.Join(dataDir, "adapters", conn) }

// Host is one connection's adapter.Host.
type Host struct {
	d    *Deps
	conn string
}

var _ adapter.Host = (*Host)(nil)

// readsStore reports whether the connection's adapter reads the store, as it
// reports now.
func (h *Host) readsStore() bool {
	return h.d.Reads != nil && slices.Contains(h.d.Reads(h.conn), adapter.HostReadStore)
}

// storeReads has the store only for a connection that reads it.
func (h *Host) storeReads() StoreReads {
	if h.readsStore() {
		return StoreReads{Store: h.d.Store}
	}
	return StoreReads{}
}

func (h *Host) RunsQueued(ctx context.Context, since, until time.Time, agent string, after int64, limit int) ([]*core.Run, error) {
	return h.storeReads().RunsQueued(ctx, since, until, agent, after, limit)
}

func (h *Host) AuditBetween(ctx context.Context, since, until time.Time, agent string, afterRun int64, afterSeq, limit int) ([]*core.AuditEntry, error) {
	return h.storeReads().AuditBetween(ctx, since, until, agent, afterRun, afterSeq, limit)
}

func (h *Host) SubjectLabel(ctx context.Context, key core.SubjectKey) (string, string, error) {
	return h.storeReads().SubjectLabel(ctx, key)
}

// mapped is a store error that is also the adapter error the Host's contract
// names, so it survives the wire.
type mapped struct{ err, as error }

func (m mapped) Error() string   { return m.err.Error() }
func (m mapped) Unwrap() []error { return []error{m.err, m.as} }

func hostErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound):
		return mapped{err, adapter.ErrNotFound}
	case errors.Is(err, store.ErrConflict):
		return mapped{err, adapter.ErrConflict}
	}
	return err
}

func notFound(format string, args ...any) error {
	return fmt.Errorf(format+": %w", append(args, adapter.ErrNotFound)...)
}

// own reports whether an audit path is under /<conn>.
func (h *Host) own(path string) bool {
	rest, ok := strings.CutPrefix(path, "/"+h.conn)
	return ok && (rest == "" || rest[0] == '/' || rest[0] == '?')
}

func (h *Host) ownEntries(es []*core.AuditEntry, err error) ([]*core.AuditEntry, error) {
	if err != nil {
		return nil, err
	}
	out := []*core.AuditEntry{}
	for _, e := range es {
		if h.own(e.Path) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (h *Host) Ledger(callID string) (adapter.Ledger, error) {
	if h.d.Ledgers == nil {
		return nil, notFound("call %s", callID)
	}
	return h.d.Ledgers(h.conn, callID)
}

// Verify runs req with the stored run, so the script is the run's.
func (h *Host) Verify(ctx context.Context, req adapter.VerifyRequest) (bool, error) {
	if req.Run == nil {
		return false, errors.New("verify needs a run")
	}
	run, err := h.GetRun(ctx, req.Run.ID)
	if err != nil {
		return false, err
	}
	if rel, err := filepath.Rel(DataDir(h.d.DataDir, h.conn), req.Source); err != nil || !filepath.IsLocal(rel) {
		return false, fmt.Errorf("verify source %s is not under connection %s's directory", req.Source, h.conn)
	}
	if h.d.Verifier == nil {
		return false, errors.New("no verifier is configured")
	}
	req.Run = run
	return h.d.Verifier.Verify(ctx, req)
}

// Judge asks with the criteria file of the agents ConfigMap the run pinned.
func (h *Host) Judge(ctx context.Context, runID int64, criteria string, input []string) (bool, error) {
	run, err := h.GetRun(ctx, runID)
	if err != nil {
		return false, err
	}
	if h.d.Judge == nil || h.d.AgentSets == nil {
		return false, errors.New("no judge is configured")
	}
	set, err := h.d.AgentSets(run.AgentsConfigMap)
	if err != nil {
		return false, fmt.Errorf("agents ConfigMap %s: %v", run.AgentsConfigMap, err)
	}
	text, ok := set.Criteria(criteria)
	if !ok {
		return false, fmt.Errorf("criteria %s is not in agents ConfigMap %s", criteria, run.AgentsConfigMap)
	}
	yes, err := h.d.Judge.Judge(ctx, text, input)
	if err != nil {
		return false, fmt.Errorf("judge: %v", err)
	}
	return yes, nil
}

// GetRun is run id if it is the connection's.
func (h *Host) GetRun(ctx context.Context, id int64) (*core.Run, error) {
	run, err := h.d.Store.GetRun(ctx, id)
	if err != nil {
		return nil, hostErr(err)
	}
	run.TokenHash = ""
	if run.Subject.Origin == h.conn {
		return run, nil
	}
	if cfg := h.config(); cfg != nil && cfg.Grant(run.Agent, h.conn) != nil {
		return run, nil
	}
	es, err := h.ownEntries(h.d.Store.RunAudit(ctx, id))
	if err != nil {
		return nil, err
	}
	if len(es) == 0 {
		return nil, notFound("run %d", id)
	}
	return run, nil
}

func (h *Host) config() *config.Config {
	if h.d.Config == nil {
		return nil
	}
	return h.d.Config()
}

func (h *Host) MarkRunPushed(ctx context.Context, id int64) error {
	if _, err := h.GetRun(ctx, id); err != nil {
		return err
	}
	return hostErr(h.d.Store.MarkRunPushed(ctx, id))
}

// RunAudit is the run's entries on the connection.
func (h *Host) RunAudit(ctx context.Context, runID int64) ([]*core.AuditEntry, error) {
	if _, err := h.GetRun(ctx, runID); err != nil {
		return nil, err
	}
	return h.ownEntries(h.d.Store.RunAudit(ctx, runID))
}

// SubjectAudit is the subject's entries on the connection.
func (h *Host) SubjectAudit(ctx context.Context, key core.SubjectKey, agent, action string) ([]*core.AuditEntry, error) {
	return h.ownEntries(h.d.Store.SubjectAudit(ctx, key, agent, action))
}

// AppendAudit writes e as an entry of its run's: the run's agent and subject,
// at a path on the connection.
func (h *Host) AppendAudit(ctx context.Context, e *core.AuditEntry) error {
	if !h.own(e.Path) {
		return fmt.Errorf("audit path %q is not under /%s", e.Path, h.conn)
	}
	run, err := h.GetRun(ctx, e.RunID)
	if err != nil {
		return err
	}
	e.Agent, e.Subject = run.Agent, run.Subject
	return hostErr(h.d.Store.AppendAudit(ctx, e))
}

// SettleAudit writes what became of one of the connection's entries.
func (h *Host) SettleAudit(ctx context.Context, e *core.AuditEntry) error {
	es, err := h.ownEntries(h.d.Store.RunAudit(ctx, e.RunID))
	if err != nil {
		return err
	}
	for _, o := range es {
		if o.Seq == e.Seq {
			return hostErr(h.d.Store.SettleAudit(ctx, e))
		}
	}
	return notFound("audit entry %d/%d", e.RunID, e.Seq)
}

func (h *Host) GetSubject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error) {
	if key.Origin != h.conn && !h.readsStore() {
		return nil, notFound("subject %s", key)
	}
	snap, err := h.d.Store.GetSubject(ctx, key)
	return snap, hostErr(err)
}

func (h *Host) GetRecord(ctx context.Context, collection, id string) (adapter.Record, error) {
	r, err := h.d.Store.GetRecord(ctx, h.conn, collection, id)
	return r, hostErr(err)
}

func (h *Host) PutRecord(ctx context.Context, r adapter.Record) (adapter.Record, error) {
	r, err := h.d.Store.PutRecord(ctx, h.conn, r)
	return r, hostErr(err)
}

func (h *Host) DeleteRecord(ctx context.Context, collection, id string, revision int64) error {
	return hostErr(h.d.Store.DeleteRecord(ctx, h.conn, collection, id, revision))
}

func (h *Host) ListRecords(ctx context.Context, collection string) ([]adapter.Record, error) {
	return h.d.Store.ListRecords(ctx, h.conn, collection)
}

func (h *Host) FindRecords(ctx context.Context, collection, field string, value any) ([]adapter.Record, error) {
	return h.d.Store.FindRecords(ctx, h.conn, collection, field, value)
}

func (h *Host) Alert(ctx context.Context, kind, text string) error {
	if h.d.Alerts == nil {
		return errors.New("no alerts are configured")
	}
	return h.d.Alerts(ctx, core.Alert{Kind: kind, Text: text})
}
