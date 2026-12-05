package store

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/jgchn/jingles/engine/internal/adapter/adaptertest"
	"github.com/jgchn/jingles/engine/internal/core"
)

func TestPinnedConfigMaps(t *testing.T) {
	s, _ := open(t)
	for i, r := range []struct {
		status core.RunStatus
		cm     string
	}{
		{core.RunQueued, "agents-a"},
		{core.RunRunning, "agents-b"},
		{core.RunRunning, "agents-b"},
		{core.RunSucceeded, "agents-c"},
		{core.RunFailed, "agents-d"},
		{core.RunQueued, ""},
	} {
		run := &core.Run{Agent: "x", Subject: adaptertest.Key(adaptertest.KindItem, fmt.Sprintf("o/r#%d", i+1)),
			Status: r.status, AgentsConfigMap: r.cm, CreatedAt: t0}
		if err := s.CreateRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.PinnedConfigMaps(ctx)
	if keys := slices.Sorted(maps.Keys(got)); err != nil || !slices.Equal(keys, []string{"agents-a", "agents-b"}) {
		t.Errorf("PinnedConfigMaps = %v, %v", keys, err)
	}
}
