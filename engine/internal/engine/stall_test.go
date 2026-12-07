package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// loopAlerts are the stall alerts' kinds sent so far.
func (h *harness) loopAlerts() []string {
	var kinds []string
	for _, a := range h.alerts.sent {
		if strings.HasPrefix(a.Kind, "loop_") {
			kinds = append(kinds, a.Kind)
		}
	}
	return kinds
}

// A Step that runs past its due time alerts once, however often it is checked,
// and once more when it finishes.
func TestStalledStepAlertsOnce(t *testing.T) {
	h := newHarness(t)
	h.src.set("a", "v1")
	entered, release := make(chan struct{}), make(chan struct{})
	enter := sync.OnceFunc(func() { close(entered) })
	h.src.stall = func(context.Context) bool { enter(); <-release; return true }
	done := make(chan struct{})
	go func() { h.step(); close(done) }()
	<-entered

	stalled := h.e.checkStall(h.ctx, nil)
	if got := h.loopAlerts(); stalled != nil || len(got) > 0 {
		t.Fatalf("a Step within its time alerted %v", got)
	}
	h.clock.Advance(h.e.inFlight.Load().due.Sub(h.clock.Now()) + time.Second)
	for range 3 {
		stalled = h.e.checkStall(h.ctx, stalled)
	}
	if got := h.loopAlerts(); stalled == nil || strings.Join(got, ",") != "loop_stalled" {
		t.Fatalf("a stalled Step alerted %v", got)
	}
	close(release)
	<-done
	if stalled = h.e.checkStall(h.ctx, stalled); stalled != nil {
		t.Error("a finished Step still counts as stalled")
	}
	if got := strings.Join(h.loopAlerts(), ","); got != "loop_stalled,loop_recovered" {
		t.Errorf("alerts = %s, want the stall then the recovery", got)
	}
}

// A loop whose Steps finish never alerts, however long it has run.
func TestHealthyLoopDoesNotAlert(t *testing.T) {
	h := newHarness(t)
	h.src.set("a", "v1")
	var stalled *step
	for range 3 {
		h.step()
		h.clock.Advance(time.Hour)
		stalled = h.e.checkStall(h.ctx, stalled)
	}
	if got := h.loopAlerts(); stalled != nil || len(got) > 0 {
		t.Errorf("a healthy loop alerted %v", got)
	}
}
