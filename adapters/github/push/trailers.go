package push

import (
	"fmt"
	"regexp"
	"strings"
)

// The trailer policy, as inference-sim's prcheck X20 (substrate/tools/prcheck/
// commits.go) has it; a commit that breaks it would fail CI on every later head.
var (
	trailerRE = regexp.MustCompile(`^([A-Za-z][A-Za-z-]*):\s*(.*)$`)
	toolRE    = regexp.MustCompile(`(?i)\b(claude|copilot|chatgpt|gpt-?\d|codex|cursor|gemini|aider|devin|anthropic|openai|bot)\b`)
	personRE  = regexp.MustCompile(`^[^<>]+ <[^<>@\s]+@[^<>\s]+>$`)
)

// TrailerProblems is what is wrong with a commit message's trailers: a
// Co-authored-by naming a tool, a Signed-off-by that is not a person, more than
// one Assisted-by line, or an empty one. The trailers are the last paragraph,
// when every line of it is a "Key: value" line.
func TrailerProblems(message string) []string {
	paras := strings.Split(strings.TrimRight(strings.ReplaceAll(message, "\r\n", "\n"), "\n"), "\n\n")
	if len(paras) < 2 {
		return nil
	}
	type trailer struct{ key, value string }
	var trailers []trailer
	for _, line := range strings.Split(paras[len(paras)-1], "\n") {
		m := trailerRE.FindStringSubmatch(line)
		if m == nil {
			return nil // not a trailer block
		}
		trailers = append(trailers, trailer{strings.ToLower(m[1]), strings.TrimSpace(m[2])})
	}
	var bad, assisted []string
	for _, t := range trailers {
		switch {
		case t.key == "co-authored-by" && toolRE.MatchString(t.value):
			bad = append(bad, fmt.Sprintf("Co-authored-by: %s names a tool", t.value))
		case t.key == "signed-off-by" && (toolRE.MatchString(t.value) || !personRE.MatchString(t.value)):
			bad = append(bad, fmt.Sprintf("Signed-off-by: %s is not a person", t.value))
		case t.key == "assisted-by":
			assisted = append(assisted, t.value)
		}
	}
	if len(assisted) > 1 {
		bad = append(bad, fmt.Sprintf("%d Assisted-by lines", len(assisted)))
	}
	for _, v := range assisted {
		if v == "" {
			bad = append(bad, "an empty Assisted-by line")
			break
		}
	}
	return bad
}
