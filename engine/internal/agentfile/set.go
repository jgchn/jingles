package agentfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Shared files every set must have.
const (
	ClaudeMD      = "CLAUDE.md"
	ClusterPrompt = "cluster-prompt.md"
)

// Problem is a file disabled from a set, with why. Agent is the name it claims,
// when that much parsed.
type Problem struct {
	File  string
	Agent string
	Err   error
}

func (p Problem) Error() string { return fmt.Sprintf("%s: %v", p.File, p.Err) }

// Set is one agents ConfigMap after validation. An invalid agent is left out of
// Agents and listed in Problems; the rest keep running.
type Set struct {
	Agents   map[string]*Agent // valid agents by name
	Files    map[string]string // every file, agents, criteria, and code alike
	Problems []Problem
}

// ConfigMap keys; data keys cannot hold a "/", so a set is flat.
var fileNameRE = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)

// Load validates a set from a ConfigMap's data, each agent against adapters
// (Parse). The error is for problems with the set as a whole (a missing shared
// file, an import in shared text), which keep the last good set current;
// per-agent problems, such as a source whose adapter has not reported, only
// disable that agent.
func Load(files map[string]string, adapters Adapters) (*Set, error) {
	s := &Set{Agents: map[string]*Agent{}, Files: files}
	var setErrs []error
	for _, name := range []string{ClaudeMD, ClusterPrompt} {
		if _, ok := files[name]; !ok {
			setErrs = append(setErrs, fmt.Errorf("%s is missing", name))
		}
	}

	claims := map[string][]*Agent{} // agent name to every file claiming it
	for _, file := range sortedKeys(files) {
		text := files[file]
		if !fileNameRE.MatchString(file) || strings.HasPrefix(file, ".") {
			setErrs = append(setErrs, fmt.Errorf("%q is not a valid file name", file))
			continue
		}
		if !strings.HasSuffix(file, ".md") {
			continue // code files (run:) are not prompts
		}
		a, err := Parse(file, text, adapters)
		if errors.Is(err, ErrNoFrontmatter) {
			// Criteria are shared text: one with an import fails the set.
			if err := checkImports(text); err != nil {
				setErrs = append(setErrs, fmt.Errorf("%s: %w", file, err))
			}
			continue
		}
		if a != nil && a.Name != "" {
			claims[a.Name] = append(claims[a.Name], a)
		}
		if err != nil {
			s.Problems = append(s.Problems, Problem{File: file, Agent: name(a), Err: err})
		}
	}
	if len(setErrs) > 0 {
		return nil, errors.Join(setErrs...)
	}

	for _, agentName := range sortedKeys(claims) {
		as := claims[agentName]
		if len(as) > 1 {
			// Which file is the real one is unknowable, so none of them runs.
			var fs []string
			for _, a := range as {
				fs = append(fs, a.File)
			}
			for _, a := range as {
				s.Problems = appendOnce(s.Problems, Problem{File: a.File, Agent: agentName,
					Err: fmt.Errorf("agent %s is defined by %s; all are disabled", agentName, strings.Join(fs, ", "))})
			}
			continue
		}
		a := as[0]
		if s.disabled(a.File) {
			continue
		}
		if err := s.checkRefs(a, claims); err != nil {
			s.Problems = append(s.Problems, Problem{File: a.File, Agent: a.Name, Err: err})
			continue
		}
		s.Agents[a.Name] = a
	}
	slices.SortFunc(s.Problems, func(a, b Problem) int { return strings.Compare(a.File, b.File) })
	return s, nil
}

// checkRefs checks what an agent names in other files.
func (s *Set) checkRefs(a *Agent, claims map[string][]*Agent) error {
	var e []error
	if a.Run != "" {
		if _, ok := s.Files[a.Run]; !ok {
			e = append(e, fmt.Errorf("run: %s is not in the set", a.Run))
		}
	}
	if a.Gate != "" {
		if _, ok := s.Criteria(a.Gate); !ok {
			e = append(e, fmt.Errorf("gate: %s is not a criteria file in the set", a.Gate))
		}
	}
	for _, state := range a.EndStates() {
		// next: needs an agent of that name to exist, valid or not: a broken fixer
		// should not take the reviewer down with it.
		if next := a.Ends[state].Next; next != "" && len(claims[next]) == 0 {
			e = append(e, fmt.Errorf("ends.%s.next: no agent %s in the set", state, next))
		}
	}
	return errors.Join(e...)
}

func (s *Set) disabled(file string) bool {
	return slices.ContainsFunc(s.Problems, func(p Problem) bool { return p.File == file })
}

// Criteria returns a file without frontmatter, such as a gate's or judge's
// criteria.
func (s *Set) Criteria(file string) (string, bool) {
	text, ok := s.Files[file]
	if !ok || !strings.HasSuffix(file, ".md") || file == ClaudeMD || file == ClusterPrompt {
		return "", false
	}
	if _, _, err := splitFrontmatter(text); !errors.Is(err, ErrNoFrontmatter) {
		return "", false
	}
	return text, true
}

// LoadDir loads a set from a directory, such as a mounted agents ConfigMap or
// config/agents/ in a checkout, as Load does. Dotfiles are skipped: the
// kubelet's ..data link and timestamped directories live beside the files.
func LoadDir(dir string, adapters Adapters) (*Set, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := map[string]string{}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		info, err := os.Stat(path) // follows the kubelet's symlinks
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		files[ent.Name()] = string(b)
	}
	return Load(files, adapters)
}

func name(a *Agent) string {
	if a == nil {
		return ""
	}
	return a.Name
}

func appendOnce(ps []Problem, p Problem) []Problem {
	for i := range ps {
		if ps[i].File == p.File {
			ps[i].Err = errors.Join(ps[i].Err, p.Err)
			return ps
		}
	}
	return append(ps, p)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
