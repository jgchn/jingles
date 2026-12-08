package engine

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// The fake adapter has a Source and nothing else: no Workspace.
func TestRunWithoutWorkspaceGetsNoMountsOrWorktree(t *testing.T) {
	h := newHarness(t)
	h.src.set("i1", "v1")
	h.step()
	if len(h.l.launched) != 1 {
		t.Fatalf("launched %d runs, want the item's", len(h.l.launched))
	}
	if spec := h.l.launched[0]; spec.Run.Subject != itemKey("i1") || len(spec.Mounts) != 0 || len(spec.Env) != 0 {
		t.Errorf("launched %v with mounts %v and env %v", spec.Run.Subject, spec.Mounts, spec.Env)
	}
}

// A run gets the tools of its subject's connection that its checkout takes,
// and every adapter's secret env names.
func TestRunGetsItsConnectionsTools(t *testing.T) {
	saved := fakeInfo
	t.Cleanup(func() { fakeInfo = saved })
	fakeInfo.Tools = []adapter.Tool{
		{Name: "fake-read", Package: "./cmd/fake-read", Allow: []string{"Bash(fake-read get *)"}},
		{Name: "fake-write", Package: "./cmd/fake-write", When: adapter.ToolWhen{Checkout: []core.Checkout{core.CheckoutWrite}}},
		{Name: "fake-own", Package: "./cmd/fake-own", RunFiles: []string{"own.out"}, When: adapter.ToolWhen{Subject: true}},
	}
	fakeInfo.SecretEnv = []string{"FAKE_PASSWORD"}
	h := newHarness(t)
	h.src.set("i1", "v1")
	h.step()
	if len(h.l.launched) != 1 {
		t.Fatalf("launched %d runs", len(h.l.launched))
	}
	spec := h.l.launched[0]
	want := []core.ToolMount{{Conn: "fake", Tools: []core.RunTool{
		{Name: "fake-read", Allow: []string{"Bash(fake-read get *)"}},
		{Name: "fake-own", Allow: []string{"Bash(fake-own *)"}, Files: []string{"own.out"}},
	}}}
	if !reflect.DeepEqual(spec.Tools, want) || !slices.Equal(spec.SecretEnv, []string{"FAKE_PASSWORD"}) {
		t.Errorf("tools %+v, secret env %v", spec.Tools, spec.SecretEnv)
	}
}

// models.long_context gives a run its model's 1M window when it holds for the
// subject, and leaves the others on the model alone.
func TestLongContextModel(t *testing.T) {
	h := newHarness(t, func(cfg *string, _ map[string]string) {
		*cfg += "models: { default: m, long_context: { watcher: 'subject.version == \"big\"' } }\n"
	})
	h.src.set("i1", "small")
	h.src.set("i2", "big")
	h.step()
	got := map[core.SubjectKey]string{}
	for _, spec := range h.l.launched {
		got[spec.Run.Subject] = spec.Model
	}
	if want := map[core.SubjectKey]string{itemKey("i1"): "m", itemKey("i2"): "m[1m]"}; !reflect.DeepEqual(got, want) {
		t.Errorf("models = %v, want %v", got, want)
	}
}

// Only Claude Code reads the [1m] suffix: a script agent keeps its model.
func TestLongContextSkipsScripts(t *testing.T) {
	h := newHarness(t, func(cfg *string, files map[string]string) {
		*cfg += "models: { default: m, long_context: { watcher: 'true' } }\n"
		files["watcher.md"] = strings.Replace(watcherMD, "runtime: claude\ntools: Read", "runtime: script\nrun: watch.py", 1)
		files["watch.py"] = "print('STATUS: DONE')\n"
	})
	h.src.set("i1", "v1")
	h.step()
	if len(h.l.launched) != 1 || h.l.launched[0].Model != "m" {
		t.Errorf("launched %+v, want one run on m", h.l.launched)
	}
}
