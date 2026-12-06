package harness

import (
	"context"
	"sync"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// Launcher is the engine's launcher, launching nothing: a run's Job is in
// Phases, which the test sets.
type Launcher struct {
	Launched []core.LaunchSpec         // every launch that succeeded, oldest first
	Tried    []core.LaunchSpec         // every launch, failed or not
	Phases   map[int64]core.JobPhase   // by run; missing is core.JobMissing
	Jobs     map[int64]core.JobPhase   // the agent Jobs at startup
	Canceled []int64                   // runs canceled
	Cleaned  []int64                   // runs cleaned up
	Active   map[int64]core.SubjectKey // the last Reconcile's argument
	// FailNext fails the next launch, once; Fail, when set, decides every
	// launch after it.
	FailNext error
	Fail     func(core.LaunchSpec) error
}

// NewLauncher is a Launcher with no Jobs.
func NewLauncher() *Launcher {
	return &Launcher{Phases: map[int64]core.JobPhase{}, Jobs: map[int64]core.JobPhase{}}
}

func (l *Launcher) Launch(_ context.Context, spec core.LaunchSpec) error {
	l.Tried = append(l.Tried, spec)
	if err := l.FailNext; err != nil {
		l.FailNext = nil
		return err
	}
	if l.Fail != nil {
		if err := l.Fail(spec); err != nil {
			return err
		}
	}
	l.Launched = append(l.Launched, spec)
	l.Phases[spec.Run.ID] = core.JobRunning
	return nil
}

func (l *Launcher) Phase(_ context.Context, id int64) (core.JobPhase, error) {
	if p, ok := l.Phases[id]; ok {
		return p, nil
	}
	return core.JobMissing, nil
}

func (l *Launcher) Cancel(_ context.Context, id int64) error {
	l.Canceled = append(l.Canceled, id)
	l.Phases[id] = core.JobFailed
	return nil
}

func (l *Launcher) Cleanup(_ context.Context, run core.Run) error {
	l.Cleaned = append(l.Cleaned, run.ID)
	return nil
}

func (l *Launcher) AgentJobs(context.Context) (map[int64]core.JobPhase, error) { return l.Jobs, nil }

func (l *Launcher) Reconcile(_ context.Context, active map[int64]core.SubjectKey) error {
	l.Active = active
	return nil
}

// AgentSets are the agents ConfigMaps: Sets by name, Name the current one. A
// test deploys a newer set by adding it and naming it.
type AgentSets struct {
	Name   string
	Sets   map[string]*AgentSet
	Pruned int // how many times the engine pruned
}

func (s *AgentSets) Current() (string, *agentfile.Set) { return s.Name, s.Sets[s.Name] }

func (s *AgentSets) Lookup(name string) (*agentfile.Set, bool) {
	set, ok := s.Sets[name]
	return set, ok
}

func (s *AgentSets) Prune(ctx context.Context, kept int, pinned func(context.Context) (map[string]bool, error)) ([]string, error) {
	s.Pruned++
	_, err := pinned(ctx)
	return nil, err
}

// Sink records the alerts or pings sent to it. Fail, when set, decides each
// send first: an alert it fails is not recorded.
type Sink struct {
	Fail func(core.Alert) error

	mu   sync.Mutex
	sent []core.Alert
}

func (s *Sink) Send(_ context.Context, a core.Alert) error {
	if s.Fail != nil {
		if err := s.Fail(a); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, a)
	return nil
}

// Sent are the alerts recorded, oldest first.
func (s *Sink) Sent() []core.Alert {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]core.Alert(nil), s.sent...)
}

// Kinds are the Kind of each alert recorded.
func (s *Sink) Kinds() []string {
	var out []string
	for _, a := range s.Sent() {
		out = append(out, a.Kind)
	}
	return out
}

// Gate answers every gate with Yes, or fails with Err.
type Gate struct {
	Yes   bool
	Err   error
	Calls int
}

func (g *Gate) Gate(context.Context, string, map[string]any) (bool, error) {
	g.Calls++
	return g.Yes, g.Err
}
