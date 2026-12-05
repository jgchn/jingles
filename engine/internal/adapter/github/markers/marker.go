package markers

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Marker is the hidden last line api-proxy appends to every body an agent posts:
//
//	<!-- <agent> run=<id> call=<seq> sha=<head> -->
//
// Today's markers parse too: <!-- pr-reviewer sha=<sha> draft=<n> -->,
// <!-- pr-fixer run=<n> reply=<i> -->, <!-- pr-fixer run=<n> -->, and the issue
// agents' <!-- issue-reviewer run=<n> -->. Fields a marker lacks are zero.
type Marker struct {
	Agent string
	Run   int64
	Call  int
	SHA   string
	Draft int64 // legacy pr-reviewer drafts
	Reply int   // legacy pr-fixer replies
}

// String formats m in the current form. SHA is left out when empty (issues have
// no head).
func (m Marker) String() string {
	s := fmt.Sprintf("<!-- %s run=%d call=%d", m.Agent, m.Run, m.Call)
	if m.SHA != "" {
		s += " sha=" + m.SHA
	}
	return s + " -->"
}

var (
	markerLineRE = regexp.MustCompile(`^<!-- ([a-z][a-z0-9-]*)((?: [a-z]+=[^ ]+)+) -->$`)
	shaRE        = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	commentRE    = regexp.MustCompile(`(?s)<!--.*?-->`)
)

// ParseMarker parses one line as a marker. Only the fields above are accepted,
// each at most once, so an arbitrary HTML comment is not a marker.
func ParseMarker(line string) (Marker, bool) {
	sm := markerLineRE.FindStringSubmatch(strings.TrimSpace(line))
	if sm == nil {
		return Marker{}, false
	}
	m := Marker{Agent: sm[1]}
	seen := map[string]bool{}
	for _, f := range strings.Fields(sm[2]) {
		k, v, _ := strings.Cut(f, "=")
		if seen[k] {
			return Marker{}, false
		}
		seen[k] = true
		var err error
		switch k {
		case "run":
			m.Run, err = positive64(v)
		case "draft":
			m.Draft, err = positive64(v)
		case "call":
			m.Call, err = positive(v)
		case "reply":
			m.Reply, err = nonNegative(v)
		case "sha":
			if !shaRE.MatchString(v) {
				err = fmt.Errorf("bad sha")
			}
			m.SHA = v
		default:
			return Marker{}, false
		}
		if err != nil {
			return Marker{}, false
		}
	}
	// Every Jingles marker names a run or a draft.
	if m.Run == 0 && m.Draft == 0 {
		return Marker{}, false
	}
	return m, true
}

// TrailingMarker returns the marker on body's last non-blank line, if there is one.
func TrailingMarker(body string) (Marker, bool) {
	body = strings.TrimRight(body, " \t\r\n")
	if i := strings.LastIndexByte(body, '\n'); i >= 0 {
		body = body[i+1:]
	}
	return ParseMarker(body)
}

// StripComments removes HTML comments and stray "<!--" and "-->" until none are
// left. Removing one can join the text around it into a new one, so it repeats;
// the result never contains "<!--", so it cannot carry or hide a marker.
func StripComments(text string) string {
	for {
		prev := text
		text = commentRE.ReplaceAllString(text, "")
		text = strings.ReplaceAll(text, "<!--", "")
		text = strings.ReplaceAll(text, "-->", "")
		if text == prev {
			return text
		}
	}
}

// WithMarker is body with every HTML comment stripped and m as its last line.
func WithMarker(body string, m Marker) string {
	text := strings.TrimSpace(StripComments(body))
	if text == "" {
		return m.String()
	}
	return text + "\n\n" + m.String()
}

var (
	positiveRE    = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)
	nonNegativeRE = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,17})$`)
)

func positive64(s string) (int64, error) {
	if !positiveRE.MatchString(s) {
		return 0, fmt.Errorf("want a positive integer")
	}
	return strconv.ParseInt(s, 10, 64)
}

func positive(s string) (int, error) {
	n, err := positive64(s)
	return int(n), err
}

func nonNegative(s string) (int, error) {
	if !nonNegativeRE.MatchString(s) {
		return 0, fmt.Errorf("want a non-negative integer")
	}
	return strconv.Atoi(s)
}
