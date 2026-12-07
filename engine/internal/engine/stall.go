package engine

import (
	"context"
	"fmt"
	"time"
)

// StallGrace is how long a Step may run past its watches' poll timeouts before
// the loop counts as stalled.
const StallGrace = 10 * time.Minute

// StallCheck is how often WatchStalls looks at the Step in flight.
const StallCheck = time.Minute

// step is a Step in flight: when it started and when it should have finished,
// each of its watches polling for up to the poll timeout.
type step struct{ started, due time.Time }

func (e *Engine) newStep() *step {
	now := e.now()
	watches := 0
	if _, set := e.d.Agents.Current(); set != nil {
		watches = len(e.watches(e.d.Config(), set))
	}
	return &step{now, now.Add(time.Duration(watches)*e.pollTimeout + StallGrace)}
}

// WatchStalls alerts once when a Step runs past its due time, and again when
// that Step finishes, until ctx ends. The loop runs Step inline, so a stalled
// Step cannot report itself: this runs on its own goroutine, the one Engine
// method safe to call while Step runs.
func (e *Engine) WatchStalls(ctx context.Context) {
	t := time.NewTicker(StallCheck)
	defer t.Stop()
	var stalled *step
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// An alert goes through an adapter too, which must not stall this.
		actx, cancel := context.WithTimeout(ctx, StallCheck)
		stalled = e.checkStall(actx, stalled)
		cancel()
	}
}

// checkStall alerts the Step in flight when it is past due and is not stalled,
// the one already alerted, and that stalled has finished. It returns the
// stalled Step, nil when none is.
func (e *Engine) checkStall(ctx context.Context, stalled *step) *step {
	cur := e.inFlight.Load()
	if stalled != nil && cur != stalled {
		e.alert(ctx, "loop_recovered", fmt.Sprintf("The engine loop is running again: the Step that started at %s has finished.", stamp(stalled.started)), nil)
		stalled = nil
	}
	if cur != nil && cur != stalled && e.now().After(cur.due) {
		e.alert(ctx, "loop_stalled", fmt.Sprintf("The engine loop is stalled: the Step that started at %s has run for %s, past its due time. No connection is polled and no run starts or finishes until it ends.",
			stamp(cur.started), e.now().Sub(cur.started).Round(time.Minute)), nil)
		return cur
	}
	return stalled
}

func stamp(t time.Time) string { return t.UTC().Format("15:04 UTC") }
