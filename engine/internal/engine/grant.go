package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jgchn/jingles/engine/internal/config"
)

// RenderGrant is the agent's grant as its prompt sees it (cluster-prompt.md's
// $JINGLES_GRANT), so the agent knows what it may do without the agent file
// repeating the grant. It is the grant on conn, the subject's connection.
func RenderGrant(cfg *config.Config, agent, conn string) string {
	g := cfg.Grant(agent, conn)
	if g == nil {
		return "No grant: every call through api-proxy is refused."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "What api-proxy lets this run do on %s, all on this run's subject unless an action says otherwise:\n", conn)
	if !g.Subjects.IsZero() {
		fmt.Fprintf(&b, "- Subjects: %s\n", strings.TrimSpace(g.Subjects.Source))
	}
	if scope := cfg.GrantScope(agent, conn); len(scope) > 0 {
		fmt.Fprintf(&b, "- %s: %s\n", cfg.ScopeLabel(conn), strings.Join(scope, ", "))
	}
	actions, scopes := cfg.Actions(conn), cfg.Scopes(conn)
	if len(g.Read) > 0 {
		var reads []string
		for _, en := range g.Read {
			var notes []string
			if reach := actions[en.Action].Reach; reach != "" {
				notes = append(notes, reach)
			} else if reach := actions[en.Action].Targets[en.Target]; reach != "" {
				notes = append(notes, reach)
			}
			if en.Max > 0 {
				notes = append(notes, fmt.Sprintf("at most %d per run", en.Max))
			}
			if len(notes) > 0 {
				reads = append(reads, fmt.Sprintf("%s (%s)", en.Action, strings.Join(notes, ", ")))
			} else {
				reads = append(reads, en.Action)
			}
		}
		fmt.Fprintf(&b, "- Read: %s\n", strings.Join(reads, ", "))
	}
	if len(g.Act) == 0 {
		b.WriteString("- Act: nothing; every write is refused.\n")
	} else {
		b.WriteString("- Act:\n")
	}
	for _, en := range g.Act {
		var notes []string
		if en.Scope != "" {
			note := "scope " + en.Scope
			if d := scopes[en.Scope].Describe; d != "" {
				note += ": " + d
			}
			notes = append(notes, note)
		}
		notes = append(notes, fmt.Sprintf("at most %d per run", cfg.CallLimit(en)))
		if reach := actions[en.Action].Targets[en.Target]; reach != "" {
			notes = append(notes, reach)
		}
		fmt.Fprintf(&b, "  - %s (%s)\n", en.Action, strings.Join(notes, ", "))
	}
	b.WriteString("Anything else is refused with a reason; a refusal is an answer, not an error to retry.")
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
