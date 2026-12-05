package adapter

import "slices"

// The optional capabilities: interfaces a handle may implement beyond its
// adapter's Info.Capabilities (a Source's extensions, and Notifier).
const (
	CapViewer       Capability = "viewer"
	CapBaseliner    Capability = "baseliner"
	CapAcknowledger Capability = "acknowledger"
	CapRunVars      Capability = "run_vars"
	CapEndActor     Capability = "end_actor"
	CapNotifier     Capability = "notifier"
)

// Capabilities lists every capability a handle may have, primary ones first.
var Capabilities = []Capability{
	CapSource, CapViewer, CapBaseliner, CapAcknowledger, CapRunVars, CapEndActor,
	CapNotifier, CapAPI, CapWorkspace, CapUpkeep,
}

// Capabler is a handle whose type implements every capability interface, of
// which it has only those Capabilities lists: a connection on an adapter in
// another process, which has what its adapter reported.
type Capabler interface {
	Capabilities() []Capability
}

// As is h as the capability interface T, if h has it: a Capabler must list
// it, and any other handle only implement it. An interface that is no
// capability is a type assertion.
func As[T any](h any) (T, bool) {
	t, ok := h.(T)
	if !ok {
		return t, false
	}
	if c, isCapabler := h.(Capabler); isCapabler {
		if cp := capabilityOf[T](); cp != "" && !slices.Contains(c.Capabilities(), cp) {
			var zero T
			return zero, false
		}
	}
	return t, true
}

// CapabilitiesOf is what h has of Capabilities, in their order.
func CapabilitiesOf(h any) []Capability {
	if c, ok := h.(Capabler); ok {
		var out []Capability
		for _, cp := range Capabilities {
			if slices.Contains(c.Capabilities(), cp) {
				out = append(out, cp)
			}
		}
		return out
	}
	var out []Capability
	for _, cp := range Capabilities {
		if implements(h, cp) {
			out = append(out, cp)
		}
	}
	return out
}

func capabilityOf[T any]() Capability {
	switch any((*T)(nil)).(type) {
	case *Source:
		return CapSource
	case *Viewer:
		return CapViewer
	case *Baseliner:
		return CapBaseliner
	case *Acknowledger:
		return CapAcknowledger
	case *RunVars:
		return CapRunVars
	case *EndActor:
		return CapEndActor
	case *Notifier:
		return CapNotifier
	case *API:
		return CapAPI
	case *Workspace:
		return CapWorkspace
	case *Upkeep:
		return CapUpkeep
	}
	return ""
}

func implements(h any, cp Capability) bool {
	var ok bool
	switch cp {
	case CapSource:
		_, ok = h.(Source)
	case CapViewer:
		_, ok = h.(Viewer)
	case CapBaseliner:
		_, ok = h.(Baseliner)
	case CapAcknowledger:
		_, ok = h.(Acknowledger)
	case CapRunVars:
		_, ok = h.(RunVars)
	case CapEndActor:
		_, ok = h.(EndActor)
	case CapNotifier:
		_, ok = h.(Notifier)
	case CapAPI:
		_, ok = h.(API)
	case CapWorkspace:
		_, ok = h.(Workspace)
	case CapUpkeep:
		_, ok = h.(Upkeep)
	}
	return ok
}
