// Package slack is the Slack adapter, API only for now: agents post to Slack
// webhooks through api-proxy (slack.post), and the engine's alerts and pings go
// to one as its Notifier. Listening to Slack (a Source) is for later.
//
// A connection's secrets are its webhooks, one per role: the role is the
// webhook's name, and its Secret holds the URL. A webhook URL is a credential
// (anyone with it can post), so it never appears in a response, a log line, an
// audit entry, or an error.
package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// Name is the adapter's name.
const Name = "slack"

// ActionPost is the one action: a message to one of the connection's webhooks.
// Its settings name the webhooks it may post to:
//
//	actions:
//	  slack.post: { webhook: digest }   # or [digest, team]
const ActionPost = "slack.post"

// WebhookPrefix is what every webhook URL starts with, so a Secret holding
// something else is not posted to.
const WebhookPrefix = "https://hooks.slack.com/"

const (
	maxBody     = 40_000 // bytes an agent may post, well over Slack's own limits
	redactedURL = "<webhook url>"
	// Notify's retries on 429 and 5xx. An agent's post is tried once: a webhook
	// has no idempotency key, so a retry could post twice.
	tries   = 4
	backoff = 2 * time.Second
	maxWait = 60 * time.Second
)

// EnvURL, set in the adapter's environment, is where webhooks are posted in
// place of WebhookPrefix (a webhook's path is kept): the end-to-end job's
// fakeslack (slacktest). Unset, posts go to the webhook URLs as they are.
const EnvURL = "JINGLES_SLACK_URL"

// Info is the Slack adapter.
var Info = adapter.Info{
	Name:         Name,
	Capabilities: []adapter.Capability{adapter.CapAPI},
	Settings:     checkSettings,
	Actions:      checkActions,
	AlertTo:      checkAlertTo,
	Pod: adapter.Pod{
		Memory: adapter.Resource{Request: "256Mi", Limit: "512Mi"},
		CPU:    adapter.Resource{Request: "100m", Limit: "1"},
	},
	Open: func(_ context.Context, c adapter.Connection) (any, error) {
		conn, err := Open(c, nil)
		if conn != nil {
			conn.base = strings.TrimSuffix(os.Getenv(EnvURL), "/")
		}
		return conn, err
	},
}

// checkSettings is Info.Settings: a Slack connection has no settings or scope.
func checkSettings(raw map[string]any, scope []string) (map[string]any, error) {
	if len(scope) > 0 {
		return nil, errors.New("a slack connection takes no scope")
	}
	for k := range raw {
		return nil, fmt.Errorf("a slack connection takes no %s", k)
	}
	return map[string]any{}, nil
}

// checkActions is Info.Actions: slack.post is the only action, its webhook:
// names one or more of the connection's secret roles, and there are no scopes.
func checkActions(d adapter.Definitions) (adapter.Vocabulary, error) {
	hooks, err := actionWebhooks(d.Actions, d.Secrets)
	v := adapter.Vocabulary{Actions: map[string]adapter.ActionSpec{}}
	for name := range hooks {
		v.Actions[name] = adapter.ActionSpec{Target: "webhook"}
	}
	for _, name := range slices.Sorted(maps.Keys(d.Scopes)) {
		err = errors.Join(err, fmt.Errorf("scopes.%s: a slack connection has no scopes", name))
	}
	return v, err
}

// checkAlertTo is Info.AlertTo: alerts go to one of the connection's webhooks,
// by its secret role.
func checkAlertTo(to string, d adapter.Definitions) error {
	if !slices.Contains(d.Secrets, to) {
		return fmt.Errorf("want one of the connection's webhooks (%s), got %q", strings.Join(d.Secrets, ", "), to)
	}
	return nil
}

// actionWebhooks is the webhooks each action may post to, by action.
func actionWebhooks(actions map[string]json.RawMessage, secrets []string) (map[string][]string, error) {
	out := map[string][]string{}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(actions)) {
		if name != ActionPost {
			errs = append(errs, fmt.Errorf("actions.%s: a slack connection's only action is %s", name, ActionPost))
			continue
		}
		var set map[string]any
		err := json.Unmarshal(actions[name], &set)
		var hooks []string
		if err == nil {
			hooks, err = webhookNames(set["webhook"])
		}
		for k := range set {
			if k != "webhook" {
				err = errors.Join(err, fmt.Errorf("unknown field %s", k))
			}
		}
		for _, h := range hooks {
			if !slices.Contains(secrets, h) {
				err = errors.Join(err, fmt.Errorf("webhook %q is not one of the connection's secrets (%s)", h, strings.Join(secrets, ", ")))
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("actions.%s: %w", name, err))
			continue
		}
		out[name] = hooks
	}
	return out, errors.Join(errs...)
}

func webhookNames(v any) ([]string, error) {
	switch v := v.(type) {
	case string:
		if v != "" {
			return []string{v}, nil
		}
	case []any:
		var out []string
		for _, h := range v {
			s, ok := h.(string)
			if !ok || s == "" {
				return nil, errors.New("webhook: want a name or a list of names")
			}
			out = append(out, s)
		}
		if len(out) > 0 {
			slices.Sort(out)
			return slices.Compact(out), nil
		}
	}
	return nil, errors.New("webhook: name the webhook (a secret role) it posts to")
}

// Conn is one open Slack connection.
type Conn struct {
	name     string
	webhooks map[string]string   // name to URL
	allowed  map[string][]string // action to the webhooks it may post to
	http     *http.Client
	base     string // EnvURL's, or ""
	// Sleep waits between Notify's tries; nil means a real timer.
	Sleep func(ctx context.Context, d time.Duration) error
	Log   *slog.Logger
}

var (
	_ adapter.API      = (*Conn)(nil)
	_ adapter.Notifier = (*Conn)(nil)
)

// Open opens connection c, posting with client (nil means one with a 30s
// timeout). Every webhook must start with WebhookPrefix.
func Open(c adapter.Connection, client *http.Client) (*Conn, error) {
	return open(c, client, WebhookPrefix)
}

func open(c adapter.Connection, client *http.Client, prefix string) (*Conn, error) {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	conn := &Conn{name: c.Name, webhooks: map[string]string{}, http: client}
	for role, v := range c.Secrets {
		u := strings.TrimSpace(string(v))
		if !strings.HasPrefix(u, prefix) {
			return nil, fmt.Errorf("webhook %s does not start with %s", role, prefix) // never the value
		}
		conn.webhooks[role] = u
	}
	// Every webhook an action names must be one of the Secrets read above.
	allowed, err := actionWebhooks(c.Actions, slices.Sorted(maps.Keys(c.Secrets)))
	if err != nil {
		return nil, err
	}
	conn.allowed = allowed
	return conn, nil
}

// PostRequest is what an agent sends to POST /<connection>/post. The body goes
// to the webhook as it is, without webhook, so it is whatever the webhook
// takes: text and blocks for an incoming webhook, a workflow's own variables
// for a workflow webhook.
type PostRequest struct {
	// Webhook names the webhook; it may be left out when the grant's action
	// reaches only one.
	Webhook string `json:"webhook,omitempty"`
}

// Handle serves one call: POST /post with a JSON object.
func (c *Conn) Handle(ctx context.Context, call adapter.Call, grant adapter.Grant) (adapter.Response, error) {
	e := call.Log.Entry()
	if call.Method != http.MethodPost || call.Path != "/post" || call.RawQuery != "" {
		return refuse(e, http.StatusNotFound, "a slack connection serves POST /"+c.name+"/post"), nil
	}
	e.Action = ActionPost
	if !slices.ContainsFunc(grant.Act, func(a adapter.Act) bool { return a.Action == ActionPost }) {
		return refuse(e, http.StatusForbidden, fmt.Sprintf("agent %s has no grant for %s on %s", grant.Agent, ActionPost, c.name)), nil
	}
	if len(call.Body) > maxBody {
		return refuse(e, http.StatusRequestEntityTooLarge, fmt.Sprintf("a post is at most %d bytes", maxBody)), nil
	}
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(call.Body, &msg); err != nil || msg == nil {
		return refuse(e, http.StatusBadRequest, `want a JSON object: {"webhook": name, "text": ...}`), nil
	}
	var req PostRequest
	if raw, ok := msg["webhook"]; ok {
		if err := json.Unmarshal(raw, &req.Webhook); err != nil {
			return refuse(e, http.StatusBadRequest, "webhook is a name"), nil
		}
		delete(msg, "webhook")
	}
	if len(msg) == 0 {
		return refuse(e, http.StatusBadRequest, "nothing to post: send text or blocks"), nil
	}
	hooks := c.allowed[ActionPost]
	if req.Webhook == "" && len(hooks) == 1 {
		req.Webhook = hooks[0]
	}
	if !slices.Contains(hooks, req.Webhook) {
		return refuse(e, http.StatusForbidden, fmt.Sprintf("%s on %s posts to webhook %s", ActionPost, c.name, strings.Join(hooks, " or "))), nil
	}
	body, _ := json.Marshal(msg)
	e.Summary, e.Body = "post to webhook "+req.Webhook, string(body)
	if err := call.Log.Count(ctx); err != nil {
		return refuse(e, http.StatusTooManyRequests, err.Error()), nil
	}
	if err := call.Log.Pending(ctx); err != nil {
		e.Outcome, e.Reason = core.AuditFailed, "cannot record the call"
		return reply(e, http.StatusInternalServerError, core.Refusal{Refused: e.Reason, Action: e.Action}), nil
	}
	res, err := c.post(ctx, c.webhooks[req.Webhook], body)
	e.Status = res.status
	if err != nil {
		// It may have landed; nothing can be asked, so it stays unknown.
		return adapter.Response{}, err
	}
	if res.problem != "" {
		e.Outcome, e.Reason = core.AuditFailed, "Slack answered "+res.problem
		return reply(e, http.StatusBadGateway, core.Refusal{Refused: e.Reason, Action: e.Action}), nil
	}
	e.Outcome = core.AuditOK
	return reply(e, http.StatusOK, map[string]any{"ok": true, "webhook": req.Webhook}), nil
}

// Settle leaves every entry as it is: a webhook cannot be asked whether a post
// landed, so an unknown post stays unknown.
func (c *Conn) Settle(context.Context, []*core.AuditEntry) error { return nil }

// MaxMessage is the longest alert Notify posts, in bytes: well under Slack's
// limits.
const MaxMessage = 3500

// Notify posts text, cut to MaxMessage, to webhook `to` as {"message": text},
// the variable the alerts workflow takes, retrying on 429 and 5xx.
func (c *Conn) Notify(ctx context.Context, to, text string) error {
	hook := c.webhooks[to]
	if hook == "" {
		return fmt.Errorf("connection %s has no webhook %s", c.name, to)
	}
	body, _ := json.Marshal(map[string]string{"message": adapter.FitMessage(text, MaxMessage)})
	wait := backoff
	var problem string
	for attempt := 1; attempt <= tries; attempt++ {
		res, err := c.post(ctx, hook, body)
		next := wait
		switch {
		case err != nil:
			problem = err.Error()
		case res.problem == "":
			return nil
		case res.status != http.StatusTooManyRequests && res.status < 500:
			return fmt.Errorf("slack webhook %s rejected the message (%s)", to, res.problem)
		default:
			problem = res.problem
			if res.retryAfter >= 0 {
				next = min(res.retryAfter, maxWait)
			}
		}
		if attempt == tries || ctx.Err() != nil {
			break
		}
		c.log().Warn("slack webhook failed, retrying", "webhook", to, "problem", problem, "in", next)
		if err := c.sleep(ctx, next); err != nil {
			return err
		}
		wait *= 2
	}
	return fmt.Errorf("slack webhook %s failed %d times (%s)", to, tries, problem)
}

// posted is Slack's answer to one post.
type posted struct {
	status     int
	problem    string        // when not 2xx: the status and Slack's reason
	retryAfter time.Duration // Retry-After, or -1
}

// post sends body once. An error means the post may or may not have landed.
// Neither it nor the problem names the URL.
func (c *Conn) post(ctx context.Context, hook string, body []byte) (posted, error) {
	res := posted{retryAfter: -1}
	target := hook
	if c.base != "" {
		target = c.base + "/" + strings.TrimPrefix(hook, WebhookPrefix)
	}
	hide := func(text string) string { return redact(redact(text, target), hook) }
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return res, errors.New("slack webhook: bad URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return res, errors.New("slack webhook: " + hide(transportError(err)))
	}
	defer resp.Body.Close()
	res.status = resp.StatusCode
	if resp.StatusCode/100 == 2 {
		return res, nil
	}
	res.problem = "HTTP " + strconv.Itoa(resp.StatusCode)
	if b, _ := io.ReadAll(io.LimitReader(resp.Body, 200)); len(bytes.TrimSpace(b)) > 0 {
		res.problem += ": " + hide(strings.ToValidUTF8(string(bytes.TrimSpace(b)), ""))
	}
	if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && ra >= 0 {
		res.retryAfter = time.Duration(ra) * time.Second
	}
	return res, nil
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

func refuse(e *core.AuditEntry, status int, reason string) adapter.Response {
	e.Outcome, e.Reason = core.AuditRefused, reason
	return reply(e, status, core.Refusal{Refused: reason, Action: e.Action})
}

func reply(e *core.AuditEntry, status int, v any) adapter.Response {
	b, _ := json.Marshal(v)
	return adapter.Response{
		Status: status, Body: b, Action: e.Action,
		Header: http.Header{"Content-Type": {"application/json; charset=utf-8"}},
	}
}

func (c *Conn) log() *slog.Logger {
	if c.Log == nil {
		return slog.Default()
	}
	return c.Log
}

func (c *Conn) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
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
