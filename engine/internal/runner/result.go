package runner

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
)

var placeholderRE = regexp.MustCompile(`\$(?:(\$)|([_A-Za-z][_A-Za-z0-9]*)|\{([_A-Za-z][_A-Za-z0-9]*)\})`)

// RenderPrompt replaces $NAME and ${NAME} with values[NAME] and $$ with $. Names
// without a value are left as written, as Python's Template.safe_substitute does,
// so the prompt can mention variables the run does not set.
func RenderPrompt(text string, values map[string]string) string {
	return placeholderRE.ReplaceAllStringFunc(text, func(m string) string {
		sub := placeholderRE.FindStringSubmatch(m)
		if sub[1] != "" {
			return "$"
		}
		name := sub[2] + sub[3]
		if v, ok := values[name]; ok {
			return v
		}
		return m
	})
}

// ResultLine is the parsed line an agent ends with, such as "VERDICT: READY (clean)".
type ResultLine struct {
	Line   string // as written, minus Markdown decoration
	State  string
	Detail string // the text in its trailing parentheses
}

// ParseResultLine finds the last "<keyword>: STATE (detail)" line in text whose
// state is one of states. Markdown emphasis, backticks, and quotes around the line
// are ignored; lines with another keyword or an unknown state are skipped.
func ParseResultLine(text, keyword string, states []string) (ResultLine, bool) {
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(keyword) + `:\s*([A-Z_]+)\b\s*(?:\((.*)\))?`)
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(strings.Trim(strings.TrimSpace(lines[i]), "*_`> "))
		m := re.FindStringSubmatch(line)
		if m == nil || !slices.Contains(states, m[1]) {
			continue
		}
		return ResultLine{Line: line, State: m[1], Detail: strings.TrimSpace(m[2])}, true
	}
	return ResultLine{}, false
}

// resultEvent is the stream-json event claude ends a transcript with.
type resultEvent struct {
	Type         string   `json:"type"`
	Result       string   `json:"result"`
	TotalCostUSD *float64 `json:"total_cost_usd"`
}

// lastResultEvent returns the transcript's last result event, if any. Lines that
// are not JSON (stderr noise, a line cut off by a kill) are skipped.
func lastResultEvent(path string) (*resultEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var last *resultEvent
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		var ev resultEvent
		if json.Unmarshal(line, &ev) == nil && ev.Type == "result" {
			last = &ev
		}
		if errors.Is(err, io.EOF) {
			return last, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// WriteResult writes ResultFile atomically, so the controller never reads half a file.
func WriteResult(runDir string, r core.RunResult) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(runDir, core.ResultFile+".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(runDir, core.ResultFile))
}
