package adapter_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
)

// notifier is an in-process handle: it has what its type implements.
type notifier struct{}

func (notifier) Notify(context.Context, string, string) error { return nil }

// everything implements every capability, as a remote handle does, and has
// only those it lists.
type everything struct {
	notifier
	caps []adapter.Capability
}

func (everything) Tick(context.Context) error                  { return nil }
func (everything) Reconcile(context.Context) error             { return nil }
func (e everything) Capabilities() []adapter.Capability        { return e.caps }
func (everything) Other(context.Context, string) (bool, error) { return true, nil }

type other interface {
	Other(context.Context, string) (bool, error)
}

func TestAsInProcess(t *testing.T) {
	var h any = notifier{}
	if _, ok := adapter.As[adapter.Notifier](h); !ok {
		t.Error("a Notifier is not asked as one")
	}
	if _, ok := adapter.As[adapter.Upkeep](h); ok {
		t.Error("a Notifier is asked as an Upkeep")
	}
	if got := adapter.CapabilitiesOf(h); !reflect.DeepEqual(got, []adapter.Capability{adapter.CapNotifier}) {
		t.Errorf("CapabilitiesOf = %v", got)
	}
}

func TestAsCapabler(t *testing.T) {
	var h any = everything{caps: []adapter.Capability{adapter.CapUpkeep}}
	if _, ok := adapter.As[adapter.Upkeep](h); !ok {
		t.Error("a listed capability is not asked as one")
	}
	// Its type is a Notifier, but it does not list one.
	if _, ok := adapter.As[adapter.Notifier](h); ok {
		t.Error("an unlisted capability is asked as one")
	}
	// What is no capability is a plain type assertion.
	if _, ok := adapter.As[other](h); !ok {
		t.Error("a non-capability interface is not asserted")
	}
	if got := adapter.CapabilitiesOf(h); !reflect.DeepEqual(got, []adapter.Capability{adapter.CapUpkeep}) {
		t.Errorf("CapabilitiesOf = %v", got)
	}
}
