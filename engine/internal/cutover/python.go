// Package cutover carries what the Python controller decided, and GitHub has no
// trace of, into the Go store once, before the Go controller first acts
// (generic-agents.md, Order and size step 2). Everything else is rebuilt by the
// engine itself at first sight, from markers on GitHub.
package cutover

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/jgchn/jingles/engine/internal/core"
)

// The script agents whose decisions are imported, by their agent file names.
const (
	Assigner   = "pr-assigner"
	CIApprover = "pr-ci-approver"
)

// Record is one script state record to write: the agent's value for a subject at
// a head, with Head "" the subject's head-less record (the CI approver's list of
// decided heads), or with Key the agent's keyed record, which spans subjects (the
// assigner's email cache, the CI approver's approvals per author).
type Record struct {
	Agent   string
	Subject core.SubjectKey
	Head    string
	Key     string
	Value   map[string]any
}

// The scripts' keyed records: config/agents/assigner.py's EMAILS_KEY and
// ci_approver.py's author_key.
const (
	EmailsKey     = "commit_emails"
	ApprovedKeyOf = "ci_approved:"
)

// Seed is the head of an agent's newest decision on a subject. The engine
// derives last_head at first sight only from marked reviews, which script agents
// never post, so without it every open PR would get one run at cutover only to
// repeat its stored answer (and its ping).
type Seed struct {
	Agent   string
	Subject core.SubjectKey
	Head    string
}

// Plan is everything an import writes. Notes are things to tell the operator.
// Paused says the Python controller was paused, which the Go one would not be.
type Plan struct {
	Records []Record
	Seeds   []Seed
	Notes   []string
	Paused  bool
}

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ReadPython reads the Python controller's database at path, read-only, into a
// Plan. Its schema is src/jingles/db.py's. ciAuto says the CI approver ran in auto
// mode, so an approve verdict Python never approved was a failed approval.
func ReadPython(ctx context.Context, path string, ciAuto bool) (*Plan, error) {
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "busy_timeout(10000)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tables, err := tableNames(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, t := range []string{"assignments", "ci_approvals", "prs", "kv"} {
		if !tables[t] {
			return nil, fmt.Errorf("%s has no %s table; is it the Python controller's jingles.db?", path, t)
		}
	}
	p := &Plan{}
	if err := p.readAssignments(ctx, db, tables["commit_emails"]); err != nil {
		return nil, fmt.Errorf("assignments: %w", err)
	}
	if err := p.readCIApprovals(ctx, db, ciAuto); err != nil {
		return nil, fmt.Errorf("ci_approvals: %w", err)
	}
	var paused string
	err = db.QueryRowContext(ctx, "SELECT value FROM kv WHERE key = 'paused'").Scan(&paused)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if paused == "1" {
		p.Paused = true
		p.Notes = append(p.Notes, "the Python controller was paused; the Go controller starts unpaused")
	}
	if err := p.noteLeftBehind(ctx, db, tables["drafts"]); err != nil {
		return nil, err
	}
	return p, nil
}

// noteLeftBehind tells the operator what of Python's own state is not carried:
// the fixer's rounds per PR, which the engine counts anew, and review drafts
// Python never posted, which are dropped.
func (p *Plan) noteLeftBehind(ctx context.Context, db *sql.DB, hasDrafts bool) error {
	var rounds, drafts int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM prs WHERE gh_state = 'open' AND round_count > 0").Scan(&rounds)
	if err != nil {
		return fmt.Errorf("prs: %w", err)
	}
	if hasDrafts {
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM drafts WHERE posted_at IS NULL").Scan(&drafts); err != nil {
			return fmt.Errorf("drafts: %w", err)
		}
	}
	p.Notes = append(p.Notes, fmt.Sprintf("not carried: the fixer's round counts (%d open PRs had rounds) "+
		"and review drafts Python never posted (%d)", rounds, drafts))
	return nil
}

func tableNames(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// decisions keeps the newest row per subject and head, and each subject's heads
// in the order they were first decided.
type decisions struct {
	byHead map[headKey]map[string]any
	heads  map[core.SubjectKey][]string
	order  []core.SubjectKey
}

type headKey struct {
	key  core.SubjectKey
	head string
}

func newDecisions() *decisions {
	return &decisions{byHead: map[headKey]map[string]any{}, heads: map[core.SubjectKey][]string{}}
}

func (d *decisions) add(key core.SubjectKey, head string, v map[string]any) {
	hk := headKey{key, head}
	if _, ok := d.byHead[hk]; !ok {
		if len(d.heads[key]) == 0 {
			d.order = append(d.order, key)
		}
		d.heads[key] = append(d.heads[key], head)
	}
	d.byHead[hk] = v
}

// records are the per-head records and, for each subject, the seed: the head of
// its newest row. Rows are read in id order, so that is the last head appended
// or overwritten.
func (d *decisions) records(agent string, newest map[core.SubjectKey]string) ([]Record, []Seed) {
	var recs []Record
	var seeds []Seed
	for _, key := range d.order {
		for _, h := range d.heads[key] {
			recs = append(recs, Record{Agent: agent, Subject: key, Head: h, Value: d.byHead[headKey{key, h}]})
		}
		seeds = append(seeds, Seed{Agent: agent, Subject: key, Head: newest[key]})
	}
	return recs, seeds
}

// assignerEnds are config/agents/assigner.py's ENDS.
var assignerEnds = map[string]string{"assign": "ASSIGN", "skip": "SKIP", "error": "ERROR"}

// readAssignments maps each assignments row to the record assigner.py writes for a
// head, and the commit email cache the Python assigner kept globally to its keyed
// record.
func (p *Plan) readAssignments(ctx context.Context, db *sql.DB, hasEmails bool) error {
	rows, err := db.QueryContext(ctx, `SELECT repo, number, head_sha, decision, decided_by, reason,
		evidence_json, decided_at, requested_at IS NOT NULL FROM assignments ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	d, newest := newDecisions(), map[core.SubjectKey]string{}
	for rows.Next() {
		var key core.SubjectKey
		var head, decision, by, reason, evidence, at string
		var requested bool
		if err := rows.Scan(&key.Repo, &key.Number, &head, &decision, &by, &reason, &evidence, &at, &requested); err != nil {
			return err
		}
		if !p.validHead(key, head) {
			continue
		}
		end, ok := assignerEnds[decision]
		if !ok {
			return fmt.Errorf("%s at %s: unknown decision %q", key, head, decision)
		}
		ev, err := jsonValue(evidence)
		if err != nil {
			return fmt.Errorf("%s at %s: evidence_json: %w", key, head, err)
		}
		d.add(key, head, map[string]any{
			"decision": decision, "decided_by": by, "reason": reason, "requested": requested,
			"end": end, "evidence": ev, "decided_at": at,
		})
		newest[key] = head
	}
	if err := rows.Err(); err != nil {
		return err
	}
	recs, seeds := d.records(Assigner, newest)
	p.Records, p.Seeds = append(p.Records, recs...), append(p.Seeds, seeds...)
	if !hasEmails {
		return nil
	}
	emails, err := commitEmails(ctx, db)
	if err != nil || len(emails) == 0 {
		return err
	}
	p.Records = append(p.Records, Record{Agent: Assigner, Key: EmailsKey, Value: emails})
	return nil
}

// commitEmails is the email to login cache, keyed and valued in lowercase as
// assigner.py keeps it; "" means GitHub links the email to no account.
func commitEmails(ctx context.Context, db *sql.DB) (map[string]any, error) {
	rows, err := db.QueryContext(ctx, "SELECT email, login FROM commit_emails ORDER BY email")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]any{}
	for rows.Next() {
		var email, login string
		if err := rows.Scan(&email, &login); err != nil {
			return nil, err
		}
		out[strings.ToLower(email)] = strings.ToLower(login)
	}
	return out, rows.Err()
}

// readCIApprovals maps each ci_approvals row to the record ci_approver.py writes
// for a head, gives each PR the head-less record listing its decided heads, oldest
// first, which the script reads to find an earlier approved head, and gives each
// author whose CI was approved the keyed record of their first approval, which
// Python's ci_approved_for_author read across PRs.
func (p *Plan) readCIApprovals(ctx context.Context, db *sql.DB, ciAuto bool) error {
	rows, err := db.QueryContext(ctx, `SELECT repo, number, head_sha, author, run_ids_json, decision,
		decided_by, reason, concerns_json, evidence_json, decided_at, approved_by
		FROM ci_approvals ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	d, newest := newDecisions(), map[core.SubjectKey]string{}
	authors := map[string]bool{}
	for rows.Next() {
		var key core.SubjectKey
		var head, author, runIDs, decision, by, reason, concernsJSON, evidence, at string
		var approvedBy sql.NullString
		if err := rows.Scan(&key.Repo, &key.Number, &head, &author, &runIDs, &decision, &by, &reason,
			&concernsJSON, &evidence, &at, &approvedBy); err != nil {
			return err
		}
		if !p.validHead(key, head) {
			continue
		}
		var concerns []string
		var ids []int64
		if err := json.Unmarshal([]byte(concernsJSON), &concerns); err != nil {
			return fmt.Errorf("%s at %s: concerns_json: %w", key, head, err)
		}
		if err := json.Unmarshal([]byte(runIDs), &ids); err != nil {
			return fmt.Errorf("%s at %s: run_ids_json: %w", key, head, err)
		}
		ev, err := jsonValue(evidence)
		if err != nil {
			return fmt.Errorf("%s at %s: evidence_json: %w", key, head, err)
		}
		// An approval may be on an older row of the same head (the verdict, then
		// my /approveci); the head stays approved.
		var approved any
		if approvedBy.Valid {
			approved = approvedBy.String
		} else if prev := d.byHead[headKey{key, head}]; prev != nil {
			approved = prev["approved_by"]
		}
		if a := strings.ToLower(author); approvedBy.Valid && a != "" && !authors[a] {
			authors[a] = true
			p.Records = append(p.Records, Record{Agent: CIApprover, Key: ApprovedKeyOf + a, Value: map[string]any{
				"repo": key.Repo, "number": key.Number, "head": head, "by": approvedBy.String,
			}})
		}
		end, detail := ciOutcome(decision, reason, concerns, approved, ciAuto)
		d.add(key, head, map[string]any{
			"decision": decision, "decided_by": by, "reason": reason, "concerns": nonNil(concerns),
			"author": author, "run_ids": nonNil(ids), "approved_by": approved,
			"end": end, "detail": detail, "evidence": ev, "decided_at": at,
		})
		newest[key] = head
	}
	if err := rows.Err(); err != nil {
		return err
	}
	recs, seeds := d.records(CIApprover, newest)
	p.Records, p.Seeds = append(p.Records, recs...), append(p.Seeds, seeds...)
	for _, key := range d.order {
		heads := make([]any, len(d.heads[key]))
		for i, h := range d.heads[key] {
			heads[i] = h
		}
		p.Records = append(p.Records, Record{Agent: CIApprover, Subject: key, Value: map[string]any{"heads": heads}})
	}
	return nil
}

// ciOutcome is config/agents/ci_approver.py's outcome() for a decision Python
// made: the end state and ping text the script would have recorded. Runs Python
// approved, automatically or by my /approveci, are APPROVED; an approve verdict
// in auto mode that Python never approved failed to. One approved on GitHub
// ("other") keeps its verdict's end, as the script leaves it. Python's error
// decisions escalated, as the script's do.
func ciOutcome(decision, reason string, concerns []string, approvedBy any, ciAuto bool) (string, string) {
	if approvedBy == "auto" || approvedBy == "me" {
		return "APPROVED", reason
	}
	if decision == "approve" {
		if ciAuto && approvedBy == nil {
			return "APPROVE_FAILED", "Couldn't approve CI: the Python controller's approval failed. Approve it on GitHub."
		}
		return "LOOKS_SAFE", "Looks safe: " + reason + " Approve it on GitHub."
	}
	more := ""
	if len(concerns) > 0 {
		more = " Concerns: " + strings.Join(concerns, "; ") + "."
	}
	return "NEEDS_LOOK", "Needs your look: " + reason + more
}

func (p *Plan) validHead(key core.SubjectKey, head string) bool {
	if shaRE.MatchString(head) && core.ValidRepo(key.Repo) && key.Number > 0 {
		return true
	}
	p.Notes = append(p.Notes, fmt.Sprintf("skipped a row for %s at %q: not a repo, PR, and full sha", key, head))
	return false
}

func jsonValue(s string) (any, error) {
	var v any
	err := json.Unmarshal([]byte(s), &v)
	return v, err
}

// nonNil keeps an empty list a list in JSON, as the scripts write it.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
