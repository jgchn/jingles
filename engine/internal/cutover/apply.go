package cutover

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/jgchn/jingles/engine/internal/store"
)

// GoSubjects counts the agent subjects in the Go store at path, without opening it
// for writing: none when it does not exist yet. Any is a sign a Go controller (or
// an import) ran, whose state the import would keep over Python's newer state.
func GoSubjects(ctx context.Context, path string) (int, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	tables, err := tableNames(ctx, db)
	if err != nil || !tables["agent_subjects"] {
		return 0, err
	}
	var n int
	err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM agent_subjects").Scan(&n)
	return n, err
}

// Result counts what Apply did.
type Result struct {
	Written, Merged, Kept int // records
	Seeded, SeedsKept     int
}

// Apply writes the plan into the Go store without undoing anything the Go
// controller has done since: a record or seed already there is kept, and a
// head-less record only gains the keys, map entries, and list items it lacks. So
// running it again changes nothing. A keyed record merges the same way. log hears
// one line per write.
func Apply(ctx context.Context, st *store.Store, p *Plan, now time.Time, log io.Writer) (Result, error) {
	var r Result
	for _, rec := range p.Records {
		var old []byte
		var err error
		if rec.Key != "" {
			old, _, err = st.GetScriptKey(ctx, rec.Agent, rec.Key)
		} else {
			old, err = st.GetScriptState(ctx, rec.Agent, rec.Subject, rec.Head)
		}
		value := rec.Value
		switch {
		case errors.Is(err, store.ErrNotFound):
			r.Written++
		case err != nil:
			return r, err
		case rec.Head != "":
			r.Kept++
			continue
		default:
			var cur map[string]any
			if err := json.Unmarshal(old, &cur); err != nil || cur == nil {
				return r, fmt.Errorf("%s: the stored record is not a JSON object", describe(rec))
			}
			if value = merge(cur, rec.Value); reflect.DeepEqual(value, cur) {
				r.Kept++
				continue
			}
			r.Merged++
		}
		b, err := json.Marshal(value)
		if err != nil {
			return r, err
		}
		if rec.Key != "" {
			err = st.PutScriptKey(ctx, rec.Agent, rec.Key, b, now)
		} else {
			err = st.PutScriptState(ctx, rec.Agent, rec.Subject, rec.Head, b, now)
		}
		if err != nil {
			return r, err
		}
		fmt.Fprintf(log, "wrote %s\n", describe(rec))
	}
	for _, s := range p.Seeds {
		_, err := st.GetAgentSubject(ctx, s.Agent, s.Subject)
		if err == nil {
			r.SeedsKept++
			continue
		}
		if !errors.Is(err, store.ErrNotFound) {
			return r, err
		}
		// No snapshot: the engine's next look is still its first sight, with this
		// last_head. Active now, as the engine marks a subject it first sees.
		a := &store.AgentSubject{Agent: s.Agent, Subject: s.Subject, FirstSeen: now, LastVersion: s.Head, UpdatedAt: now}
		if err := st.PutAgentSubject(ctx, a); err != nil {
			return r, err
		}
		if err := st.PutMarks(ctx, s.Agent, s.Subject, store.Marks{ActiveAt: now}); err != nil {
			return r, err
		}
		r.Seeded++
		fmt.Fprintf(log, "seeded %s\n", describeSeed(s))
	}
	return r, nil
}

// merge is cur with what it lacks from add: missing keys, missing entries of maps
// both have, and missing items of lists both have, which go first (Python's
// decisions are older than any the Go controller made). cur wins otherwise.
func merge(cur, add map[string]any) map[string]any {
	out := make(map[string]any, len(cur)+len(add))
	for k, v := range cur {
		out[k] = v
	}
	for k, v := range add {
		switch have := out[k].(type) {
		case nil:
			if _, ok := out[k]; !ok {
				out[k] = v
			}
		case map[string]any:
			if m, ok := v.(map[string]any); ok {
				merged := make(map[string]any, len(have)+len(m))
				for mk, mv := range m {
					merged[mk] = mv
				}
				for mk, mv := range have {
					merged[mk] = mv
				}
				out[k] = merged
			}
		case []any:
			if l, ok := v.([]any); ok {
				var front []any
				for _, it := range l {
					if !slices.ContainsFunc(have, func(h any) bool { return reflect.DeepEqual(h, it) }) {
						front = append(front, it)
					}
				}
				out[k] = append(front, have...)
			}
		}
	}
	return out
}

func describe(r Record) string {
	if r.Key != "" {
		return fmt.Sprintf("%s state %s", r.Agent, r.Key)
	}
	if r.Head == "" {
		return fmt.Sprintf("%s state for %s (head-less)", r.Agent, r.Subject)
	}
	return fmt.Sprintf("%s state for %s at %s: %v", r.Agent, r.Subject, r.Head[:12], r.Value["end"])
}

func describeSeed(s Seed) string {
	return fmt.Sprintf("%s last_head for %s: %s", s.Agent, s.Subject, s.Head[:12])
}

// Print writes the plan as a dry run: what Apply would write into an empty
// store. Into one the Go controller has used, it keeps what is there.
func Print(p *Plan, log io.Writer) {
	for _, rec := range p.Records {
		fmt.Fprintf(log, "would write %s\n", describe(rec))
	}
	for _, s := range p.Seeds {
		fmt.Fprintf(log, "would seed %s\n", describeSeed(s))
	}
}
