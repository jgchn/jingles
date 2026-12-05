// Package alert is the engine's alert sink (generic-agents.md, "Alerts and
// Slack"): alerts and pings go to the connection config.yaml's alerts: names,
// through its adapter's Notifier (a Slack webhook, a GitHub issue comment), or
// nowhere. The sink holds no credential: the connection does. When a ping goes
// out (once per head, after quiet hours) is the engine's rule; how often an
// engine alert may repeat is Limited's.
package alert

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

const maxMessage = 3500 // characters, well under Slack's limits

// Sink delivers alerts to the configured connection. It implements
// core.AlertSink.
type Sink struct {
	Config func() *config.Config
	// Notifier is connection conn's Notifier, opened as every capability of
	// the connection is.
	Notifier func(ctx context.Context, conn string) (adapter.Notifier, error)
	Log      *slog.Logger
}

var _ core.AlertSink = (*Sink)(nil)

// Send delivers a now. Without alerts.connection it only logs it.
func (s *Sink) Send(ctx context.Context, a core.Alert) error {
	cfg := s.Config()
	text := Format(a)
	if cfg.Alerts.Connection == "" {
		s.log().Info("alert (no alerts connection configured)", "kind", a.Kind, "text", text)
		return nil
	}
	n, err := s.Notifier(ctx, cfg.Alerts.Connection)
	if err != nil {
		return err
	}
	return n.Notify(ctx, cfg.Alerts.To(), text)
}

// Format is the alert as one message: its text, cut to fit, then where to look,
// which a long detail never cuts off.
func Format(a core.Alert) string {
	text := a.Text
	if len(text) > maxMessage {
		text = strings.ToValidUTF8(text[:maxMessage], "") + "..."
	}
	if a.URL != "" && !strings.Contains(text, a.URL) {
		text += " " + a.URL
	}
	return text
}

func (s *Sink) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// RateLimit is how often one kind of engine alert may go out, as today.
const RateLimit = time.Hour

// Limited sends at most one alert of each kind per RateLimit, so a failure that
// repeats every cycle messages me once an hour. It stamps a kind only after a
// successful send, so a sink failure does not mute the next one. Pings do not go
// through it: they are once per head already.
type Limited struct {
	Sink  core.AlertSink
	Store *store.Store
	Clock core.Clock
}

var _ core.AlertSink = (*Limited)(nil)

func (l *Limited) Send(ctx context.Context, a core.Alert) error {
	key := "alert:" + a.Kind
	now := l.Clock.Now()
	if v, err := l.Store.GetKV(ctx, key); err == nil {
		if last, err := time.Parse(time.RFC3339Nano, v); err == nil && now.Sub(last) < RateLimit {
			return nil
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := l.Sink.Send(ctx, a); err != nil {
		return err
	}
	return l.Store.SetKV(ctx, key, now.UTC().Format(time.RFC3339Nano), now)
}
