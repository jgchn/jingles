package k8s

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// AgentSets discovers the agents ConfigMaps (those with the agents label) and
// keeps the newest one that validates current. A newer one that fails keeps the
// last good one current, so a bad deploy never stops the agents. Runs pin a
// ConfigMap by name, and Lookup finds older ones for them. Agents are checked
// against what their adapters reported, again whenever that changes (Recheck).
type AgentSets struct {
	client    kubernetes.Interface
	namespace string
	label     string // a label key; any value marks an agents ConfigMap
	adapters  agentfile.Adapters
	// report is called with what is wrong with a ConfigMap: once with why it is
	// not a valid set, and for the current set, whenever the agents it has to
	// disable change.
	report func(configMap string, err error)

	mu       sync.Mutex
	sets     map[string]*loadedSet // every agents ConfigMap seen, by name
	current  string
	reported map[types.UID]string // what was reported of each ConfigMap
}

type loadedSet struct {
	cm  *corev1.ConfigMap
	set *agentfile.Set // nil when err != nil
	err error
}

// NewAgentSets watches namespace for ConfigMaps with label, checking their
// agents against adapters. report may be nil.
func NewAgentSets(client kubernetes.Interface, namespace, label string, adapters agentfile.Adapters, report func(configMap string, err error)) *AgentSets {
	if report == nil {
		report = func(string, error) {}
	}
	return &AgentSets{client: client, namespace: namespace, label: label, adapters: adapters, report: report,
		sets: map[string]*loadedSet{}, reported: map[types.UID]string{}}
}

// Start lists and then watches the agents ConfigMaps until ctx ends. It returns
// once the first list is loaded, so Current is ready for the engine's first cycle.
func (a *AgentSets) Start(ctx context.Context) error {
	factory := informers.NewSharedInformerFactoryWithOptions(a.client, 0,
		informers.WithNamespace(a.namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = a.label }))
	inf := factory.Core().V1().ConfigMaps()
	lister := inf.Lister()
	refresh := func() {
		cms, err := lister.List(labels.Everything())
		if err == nil {
			a.Update(cms)
		}
	}
	// Any change is handled by reloading from the cache: sets are cached by UID, so
	// only new ConfigMaps are parsed.
	if _, err := inf.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { refresh() },
		UpdateFunc: func(any, any) { refresh() },
		DeleteFunc: func(any) { refresh() },
	}); err != nil {
		return err
	}
	factory.Start(ctx.Done())
	for typ, ok := range factory.WaitForCacheSync(ctx.Done()) {
		if !ok {
			return fmt.Errorf("listing agents ConfigMaps (%v): %w", typ, context.Cause(ctx))
		}
	}
	refresh()
	return nil
}

// Update loads cms, the agents ConfigMaps now present, and picks the current one.
// Start calls it on every change; tests call it directly.
func (a *AgentSets) Update(cms []*corev1.ConfigMap) {
	a.mu.Lock()
	seen := map[string]*loadedSet{}
	for _, cm := range cms {
		ls := a.sets[cm.Name]
		if ls == nil || ls.cm.UID != cm.UID {
			ls = load(cm, a.adapters)
		}
		seen[cm.Name] = ls
	}
	a.sets = seen
	a.settle()
}

// Recheck checks every set's agents again, after their adapters reported
// something new.
func (a *AgentSets) Recheck() {
	a.mu.Lock()
	for name, ls := range a.sets {
		a.sets[name] = load(ls.cm, a.adapters)
	}
	a.settle()
}

// settle picks the current set and reports what is new; a.mu is held, and is
// released before the reports go out, so report may call Current.
func (a *AgentSets) settle() {
	type report struct {
		name string
		err  error
	}
	var reports []report
	defer func() {
		a.mu.Unlock()
		for _, r := range reports {
			a.report(r.name, r.err)
		}
	}()
	seen := a.sets
	a.current = ""
	for _, name := range newestFirst(seen) {
		if seen[name].err == nil {
			a.current = name
			break
		}
	}
	for _, name := range newestFirst(seen) {
		ls := seen[name]
		var err error
		switch {
		case ls.err != nil:
			err = ls.err
			if a.current != "" {
				err = fmt.Errorf("%w; keeping %s", err, a.current)
			}
		case name == a.current && len(ls.set.Problems) > 0:
			var errs []error
			for _, p := range ls.set.Problems {
				errs = append(errs, p)
			}
			err = fmt.Errorf("agents disabled: %w", errors.Join(errs...))
		}
		// A set error is reported once; the agents a current set disables, each
		// time they change.
		uid := ls.cm.UID
		if err != nil && a.reported[uid] != err.Error() && (ls.err == nil || a.reported[uid] == "") {
			a.reported[uid] = err.Error()
			reports = append(reports, report{name, err})
		} else if err == nil && name == a.current {
			a.reported[uid] = ""
		}
	}
}

func load(cm *corev1.ConfigMap, adapters agentfile.Adapters) *loadedSet {
	ls := &loadedSet{cm: cm}
	switch {
	// Runs pin a ConfigMap by name; only an immutable one cannot change under them.
	case cm.Immutable == nil || !*cm.Immutable:
		ls.err = errors.New("not immutable")
	case len(cm.BinaryData) > 0:
		ls.err = errors.New("has binaryData; agent files are text")
	default:
		ls.set, ls.err = agentfile.Load(cm.Data, adapters)
	}
	return ls
}

// newestFirst orders by creation time, then by name for ConfigMaps created in the
// same second.
func newestFirst(sets map[string]*loadedSet) []string {
	names := make([]string, 0, len(sets))
	for n := range sets {
		names = append(names, n)
	}
	slices.SortFunc(names, func(x, y string) int {
		if c := sets[y].cm.CreationTimestamp.Compare(sets[x].cm.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(y, x)
	})
	return names
}

// Current is the newest valid agents ConfigMap and its set; "" and nil until one
// exists. New runs pin it.
func (a *AgentSets) Current() (string, *agentfile.Set) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current == "" {
		return "", nil
	}
	return a.current, a.sets[a.current].set
}

// Lookup is the set of the agents ConfigMap a run pinned, if it still exists and
// is valid.
func (a *AgentSets) Lookup(name string) (*agentfile.Set, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ls := a.sets[name]
	if ls == nil || ls.err != nil {
		return nil, false
	}
	return ls.set, true
}

// Prune keeps the newest kept agents ConfigMaps, the current one, and every one
// pinned (by queued or running runs, store.PinnedConfigMaps) and deletes the rest.
// It lists from the API rather than the cache, so it never acts on a stale view.
// It returns the names deleted.
func (a *AgentSets) Prune(ctx context.Context, kept int, pinned func(context.Context) (map[string]bool, error)) ([]string, error) {
	list, err := a.client.CoreV1().ConfigMaps(a.namespace).List(ctx, metav1.ListOptions{LabelSelector: a.label})
	if err != nil {
		return nil, err
	}
	// Read the pins after the list: a run queued meanwhile pins the current one,
	// which is always kept.
	pins, err := pinned(ctx)
	if err != nil {
		return nil, err
	}
	current, _ := a.Current()
	byAge := map[string]*loadedSet{}
	for i, cm := range list.Items {
		byAge[cm.Name] = &loadedSet{cm: &list.Items[i]}
	}
	var deleted []string
	var errs []error
	for i, name := range newestFirst(byAge) {
		if i < kept || name == current || pins[name] {
			continue
		}
		err := a.client.CoreV1().ConfigMaps(a.namespace).Delete(ctx, name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
			continue
		}
		deleted = append(deleted, name)
	}
	return deleted, errors.Join(errs...)
}
