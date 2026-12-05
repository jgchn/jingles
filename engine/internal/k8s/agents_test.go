package k8s

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

const agentsLabel = "jingles.io/agents"

const reviewer = `---
kind: agent
name: pr-reviewer
description: "Reviews a PR."
tools: [Read]
source: { connection: fake, kind: item }
triggers:
  new_code: old.version != new.version
result_line: VERDICT
ends:
  READY: {}
---
You review one PR.
`

// broken is an agent file that fails validation; it disables only itself.
const broken = "---\nkind: agent\nname: broken\n---\nbody\n"

var t0 = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

func agentsCM(name string, age time.Duration, data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-" + name),
			Labels:            map[string]string{agentsLabel: "true"},
			CreationTimestamp: metav1.NewTime(t0.Add(-age))},
		Immutable: ptr(true),
		Data:      data,
	}
}

func validData() map[string]string {
	return map[string]string{"CLAUDE.md": "rules", "cluster-prompt.md": "cluster", "pr-reviewer.md": reviewer}
}

type reports struct{ got []string }

func (r *reports) add(cm string, err error) { r.got = append(r.got, cm+": "+err.Error()) }

func TestNewestValidSetWins(t *testing.T) {
	r := &reports{}
	a := NewAgentSets(nil, ns, agentsLabel, nil, r.add)
	old := agentsCM("agents-old", 2*time.Hour, validData())
	mid := agentsCM("agents-mid", time.Hour, validData())
	a.Update([]*corev1.ConfigMap{old, mid})
	if name, set := a.Current(); name != "agents-mid" || set.Agents["pr-reviewer"] == nil {
		t.Errorf("Current = %s, %v", name, set)
	}
	if _, ok := a.Lookup("agents-old"); !ok {
		t.Error("an older valid set must stay available to the runs pinning it")
	}

	// A newer set that fails keeps the last good one current, with one report.
	bad := validData()
	delete(bad, "CLAUDE.md")
	newer := agentsCM("agents-new", 0, bad)
	for range 2 {
		a.Update([]*corev1.ConfigMap{old, mid, newer})
	}
	if name, _ := a.Current(); name != "agents-mid" {
		t.Errorf("Current after a bad deploy = %s", name)
	}
	if _, ok := a.Lookup("agents-new"); ok {
		t.Error("an invalid set was looked up")
	}
	if len(r.got) != 1 || !strings.Contains(r.got[0], "agents-new: CLAUDE.md is missing; keeping agents-mid") {
		t.Errorf("reports = %q", r.got)
	}

	// Mutable or binary ConfigMaps could change under a running agent: never current.
	mutable := agentsCM("agents-mutable", -time.Hour, validData())
	mutable.Immutable = nil
	binary := agentsCM("agents-binary", -2*time.Hour, validData())
	binary.BinaryData = map[string][]byte{"x.bin": {0}}
	a.Update([]*corev1.ConfigMap{old, mid, newer, mutable, binary})
	if name, _ := a.Current(); name != "agents-mid" {
		t.Errorf("Current = %s", name)
	}
	if len(r.got) != 3 || !strings.Contains(r.got[1], "has binaryData") || !strings.Contains(r.got[2], "not immutable") {
		t.Errorf("reports = %q", r.got)
	}

	// A fixed deploy becomes current; its disabled agent is reported once.
	withBroken := validData()
	withBroken["broken.md"] = broken
	fixed := agentsCM("agents-fixed", -3*time.Hour, withBroken)
	a.Update([]*corev1.ConfigMap{old, mid, newer, fixed})
	a.Update([]*corev1.ConfigMap{old, mid, newer, fixed})
	name, set := a.Current()
	if name != "agents-fixed" || set.Agents["pr-reviewer"] == nil || set.Agents["broken"] != nil {
		t.Errorf("Current = %s, %v", name, set)
	}
	if len(r.got) != 4 || !strings.HasPrefix(r.got[3], "agents-fixed: agents disabled: broken.md") {
		t.Errorf("reports = %q", r.got)
	}

	// Deleted ConfigMaps are forgotten.
	a.Update([]*corev1.ConfigMap{fixed})
	if _, ok := a.Lookup("agents-old"); ok {
		t.Error("a deleted set was looked up")
	}
	a.Update(nil)
	if name, set := a.Current(); name != "" || set != nil {
		t.Errorf("Current with none = %s, %v", name, set)
	}
}

func TestStartWatchesTheLabeledConfigMaps(t *testing.T) {
	unlabeled := agentsCM("other", -time.Hour, validData())
	unlabeled.Labels = nil
	client := fake.NewClientset(agentsCM("agents-a", time.Hour, validData()), unlabeled)
	a := NewAgentSets(client, ns, agentsLabel, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if name, _ := a.Current(); name != "agents-a" {
		t.Fatalf("Current after Start = %q", name)
	}
	if _, err := client.CoreV1().ConfigMaps(ns).Create(ctx, agentsCM("agents-b", 0, validData()), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for name, _ := a.Current(); name != "agents-b"; name, _ = a.Current() {
		if time.Now().After(deadline) {
			t.Fatalf("the watch never made agents-b current; Current = %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPruneKeepsTheNewestAndPinned(t *testing.T) {
	var objs []runtime.Object
	var cms []*corev1.ConfigMap
	for i, name := range []string{"a0", "a1", "a2", "a3", "a4", "a5"} { // a0 is newest
		cm := agentsCM(name, time.Duration(i)*time.Hour, validData())
		objs, cms = append(objs, cm), append(cms, cm)
	}
	other := agentsCM("unlabeled", 10*time.Hour, nil)
	other.Labels = nil
	objs = append(objs, other)
	client := fake.NewClientset(objs...)
	a := NewAgentSets(client, ns, agentsLabel, nil, nil)
	a.Update(cms)

	pinned := func(context.Context) (map[string]bool, error) { return map[string]bool{"a4": true}, nil }
	deleted, err := a.Prune(ctx, 2, pinned)
	slices.Sort(deleted)
	if err != nil || !slices.Equal(deleted, []string{"a2", "a3", "a5"}) {
		t.Errorf("Prune deleted %v, %v", deleted, err)
	}
	list, _ := client.CoreV1().ConfigMaps(ns).List(ctx, metav1.ListOptions{})
	var left []string
	for _, cm := range list.Items {
		left = append(left, cm.Name)
	}
	slices.Sort(left)
	if !slices.Equal(left, []string{"a0", "a1", "a4", "unlabeled"}) {
		t.Errorf("left = %v", left)
	}

	// The current set is kept even when newer broken ones push it out of the newest N.
	bad := validData()
	delete(bad, "CLAUDE.md")
	client = fake.NewClientset(agentsCM("bad1", 0, bad), agentsCM("bad2", time.Minute, bad), agentsCM("good", time.Hour, validData()))
	a = NewAgentSets(client, ns, agentsLabel, nil, nil)
	a.Update([]*corev1.ConfigMap{agentsCM("bad1", 0, bad), agentsCM("bad2", time.Minute, bad), agentsCM("good", time.Hour, validData())})
	none := func(context.Context) (map[string]bool, error) { return nil, nil }
	if deleted, err := a.Prune(ctx, 1, none); err != nil || !slices.Equal(deleted, []string{"bad2"}) {
		t.Errorf("Prune deleted %v, %v", deleted, err)
	}

	// No pins, no deletes.
	failing := func(context.Context) (map[string]bool, error) { return nil, errors.New("db down") }
	if deleted, err := a.Prune(ctx, 0, failing); err == nil || len(deleted) != 0 {
		t.Errorf("Prune without pins = %v, %v", deleted, err)
	}
}
