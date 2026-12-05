// Package alert is the engine's minimal alert sink (generic-agents.md, "Alerts and
// Slack"): alerts and pings go to a Slack workflow webhook, a comment on a GitHub
// issue, or nowhere. When a ping goes out (once per head, after quiet hours) is
// the engine's rule; how often an engine alert may repeat is Limited's.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
	"github.com/jgchn/jingles/engine/internal/store"
)

// EnvGitHubToken holds the token the github sink comments with: one that can
// write issues in the alerts repo (the jgchn token), which no other part of
// Jingles holds.
const EnvGitHubToken = "GITHUB_ALERTS_TOKEN"

// Webhook delivery, as today's WebhookSender: a few tries on 429 and 5xx.
const (
	tries       = 4
	backoff     = 2 * time.Second
	maxWait     = 60 * time.Second
	maxMessage  = 3500 // characters, well under Slack's limits
	redactedURL = "<webhook url>"
)

// Sink delivers alerts to the configured sink. It implements core.AlertSink.
type Sink struct {
	Config func() *config.Config
	// GitHub comments on alerts.github_issue with core.TokenWrite; nil (no token
	// configured) means github alerts are logged and dropped.
	GitHub core.GitHub
	HTTP   *http.Client // nil means a client with a 30s timeout
	// WebhookURL returns the Slack webhook URL; nil means the config's env var.
	WebhookURL func() (string, error)
	Sleep      func(ctx context.Context, d time.Duration) error // nil means a real timer
	Log        *slog.Logger
}

var _ core.AlertSink = (*Sink)(nil)

// Send delivers a now. A sink of none only logs it.
func (s *Sink) Send(ctx context.Context, a core.Alert) error {
	cfg := s.Config()
	text := Format(a)
	switch cfg.Alerts.Sink {
	case config.SinkSlack:
		return s.slack(ctx, cfg, text)
	case config.SinkGitHub:
		return s.github(ctx, cfg, text)
	}
	s.log().Info("alert (no sink configured)", "kind", a.Kind, "text", text)
	return nil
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

func (s *Sink) slack(ctx context.Context, cfg *config.Config, text string) error {
	get := s.WebhookURL
	if get == nil {
		get = cfg.SlackWebhookURL
	}
	hook, err := get()
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"message": text})
	client := s.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	wait := backoff
	var problem string
	for attempt := 1; attempt <= tries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, hook, bytes.NewReader(body))
		if err != nil {
			return errors.New("slack webhook: bad URL") // the URL itself is a secret
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		next := wait
		if err != nil {
			problem = redact(transportError(err), hook)
		} else {
			resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				return nil
			}
			problem = "HTTP " + strconv.Itoa(resp.StatusCode)
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return fmt.Errorf("slack webhook rejected the message (%s)", problem)
			}
			if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && ra >= 0 {
				next = min(time.Duration(ra)*time.Second, maxWait)
			}
		}
		if attempt == tries || ctx.Err() != nil {
			break
		}
		s.log().Warn("slack webhook failed, retrying", "problem", problem, "in", next)
		if err := s.sleep(ctx, next); err != nil {
			return err
		}
		wait *= 2
	}
	return fmt.Errorf("slack webhook failed %d times (%s)", tries, problem)
}

// transportError drops the URL that net/http puts in its errors.
func transportError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Op + ": " + ue.Err.Error()
	}
	return err.Error()
}

// redact removes the webhook URL and its path, which is as secret as the whole.
func redact(text, hook string) string {
	text = strings.ReplaceAll(text, hook, redactedURL)
	if u, err := url.Parse(hook); err == nil && len(u.Path) > 1 {
		text = strings.ReplaceAll(text, u.Path, redactedURL)
	}
	return text
}

func (s *Sink) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *Sink) github(ctx context.Context, cfg *config.Config, text string) error {
	if s.GitHub == nil {
		s.log().Warn("alert dropped: the github sink has no token ("+EnvGitHubToken+")", "text", text)
		return nil
	}
	key, err := github.ParseRef(cfg.Alerts.GitHubIssue)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"body": text})
	resp, err := s.GitHub.REST(ctx, core.RESTRequest{
		Token: core.TokenWrite, Method: http.MethodPost, Body: body,
		Path: fmt.Sprintf("/repos/%s/issues/%d/comments", key.Repo, key.Number),
	})
	if err != nil {
		return err
	}
	if resp.Status/100 != 2 {
		return fmt.Errorf("commenting on %s: HTTP %d", key, resp.Status)
	}
	return nil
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
