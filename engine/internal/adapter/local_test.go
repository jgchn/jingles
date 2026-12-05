package adapter

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// viewer is an in-process source that keeps what it was given.
type viewer struct{ seen []core.Snapshot }

func (*viewer) Kinds() []adapter.KindSchema { return []adapter.KindSchema{adaptertest.ThingSchema} }
func (v *viewer) Poll(_ context.Context, w adapter.Watch) ([]adapter.Change, error) {
	for _, s := range w.Last {
		v.seen = append(v.seen, s)
	}
	return nil, nil
}
func (v *viewer) View(snap core.Snapshot, _ map[string]any) core.Snapshot {
	v.seen = append(v.seen, snap)
	return snap
}

// A connection opened in the controller's process has what its adapter's
// handle has, and its adapter gets stored snapshots as its own type.
func TestLocalHandle(t *testing.T) {
	v := &viewer{}
	host := adaptertest.NewHost()
	th := &adaptertest.Thing{Origin: adaptertest.FullName, ID: "a", Rev: 1, At: time.Unix(5, 0).UTC(), TTL: time.Minute}
	var opened adapter.Connection
	cs := &Connections{
		Connection: func(name string) (string, adapter.Connection, error) {
			return adaptertest.Name, adapter.Connection{Name: name, Host: host}, nil
		},
		Open: func(_ context.Context, _ string, c adapter.Connection) (any, error) { opened = c; return v, nil },
	}
	h, err := cs.Handle(context.Background(), adaptertest.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got := adapter.CapabilitiesOf(h); !reflect.DeepEqual(got, []adapter.Capability{adapter.CapSource, adapter.CapViewer}) {
		t.Errorf("capabilities %v", got)
	}
	if _, ok := adapter.As[adapter.Upkeep](h); ok {
		t.Error("the handle is asked as an Upkeep it does not have")
	}
	if _, ok := adapter.As[LegacyDecoder](h); !ok {
		t.Error("the handle cannot read old snapshots")
	}

	w, err := rpc.Encode(th)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := rpc.DecodeSnapshot(w, adaptertest.ThingSchema)
	if err != nil {
		t.Fatal(err)
	}
	// As the controller's Host gives it from the store.
	host.AddSubject(stored)
	src, _ := adapter.As[adapter.Source](h)
	if _, err := src.Poll(context.Background(), adapter.Watch{Last: map[core.SubjectKey]core.Snapshot{th.Key(): stored}}); err != nil {
		t.Fatal(err)
	}
	vw, _ := adapter.As[adapter.Viewer](h)
	vw.View(stored, nil)
	if len(v.seen) != 2 {
		t.Errorf("the adapter saw %d snapshots", len(v.seen))
	}
	for _, s := range v.seen {
		if got, ok := s.(*adaptertest.Thing); !ok || got.TTL != th.TTL {
			t.Errorf("the adapter got %#v", s)
		}
	}
	got, err := opened.Host.GetSubject(context.Background(), th.Key())
	if _, ok := got.(*adaptertest.Thing); err != nil || !ok {
		t.Errorf("its Host's GetSubject = %#v, %v", got, err)
	}
}
