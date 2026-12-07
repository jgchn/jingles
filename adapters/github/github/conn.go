package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/markers"
)

// API is the GitHub calls a connection makes beyond its Source's reads;
// *github.Client is one.
type API interface {
	Client
	REST(ctx context.Context, r ghcore.RESTRequest) (*ghcore.Response, error)
	// MarkedReviews are the reviews Jingles posted on a PR, oldest first.
	MarkedReviews(ctx context.Context, ref ghclient.Ref) ([]ghclient.Posted, error)
}

// Mirrors keeps each repo's read-only mirror; *mirror.Mirrors is one.
type Mirrors interface {
	Dir(repo string) string
	Sync(ctx context.Context, repo, token string) error
}

// Deps are what a connection works with beyond its client, which Open makes
// from the Connection and tests replace. Zero fields leave the work they serve
// undone (with an error where a run needs it).
type Deps struct {
	Mirrors Mirrors // the Workspace's mirrors
	// Reviews is review delivery over the connection's client: its Upkeep, and
	// (in ghapi) the built-in behind pr.review. It is passed in rather than
	// imported because review builds on ghapi, which imports this package.
	Reviews func(client API) adapter.Upkeep
	Clock   core.Clock // nil means the system clock
}

// Conn is one open GitHub connection: its Source, Workspace, Upkeep, and end
// actions over one client.
type Conn struct {
	*Source
	api   API
	deps  Deps
	host  adapter.Host // the Connection's: the audit of end actions' writes
	token string       // the write token, which mirror fetches use

	mu     sync.Mutex
	synced map[string]time.Time // each mirror's last fetch
}

var (
	_ adapter.Workspace    = (*Conn)(nil)
	_ adapter.Upkeep       = (*Conn)(nil)
	_ adapter.EndActor     = (*Conn)(nil)
	_ adapter.Baseliner    = (*Conn)(nil)
	_ adapter.Acknowledger = (*Conn)(nil)
	_ adapter.Notifier     = (*Conn)(nil)
	_ adapter.RunVars      = (*Conn)(nil)
)

// New is connection c over api.
func New(c adapter.Connection, api API, d Deps) (*Conn, error) {
	src, err := NewSource(api, c, d.Clock)
	if err != nil {
		return nil, err
	}
	d.Clock = src.clock
	return &Conn{Source: src, api: api, deps: d, host: c.Host, token: secret(c, "write"), synced: map[string]time.Time{}}, nil
}

// Open opens connection c with a client over its tokens.
func Open(_ context.Context, c adapter.Connection, d Deps) (*Conn, error) {
	set, err := SettingsOf(c)
	if err != nil {
		return nil, err
	}
	tokens := ghclient.Tokens{Write: secret(c, "write"), Read: secret(c, "read"), Public: secret(c, "public")}
	// A connection with only a write token reads with it too.
	snapToken := ghcore.TokenRead
	if tokens.Read == "" {
		snapToken = ghcore.TokenWrite
	}
	// The client reports team lookup failures through the Source, which exists
	// only once the client does.
	var conn *Conn
	client, err := ghclient.New(ghclient.Options{
		Owner: set.Owner, Origin: c.Name, Tokens: tokens, BaseURL: set.APIURL, SnapshotToken: snapToken,
		// Team lookups need Organization members read, which only the write token has.
		TeamsToken:   ghcore.TokenWrite,
		OnTeamsError: func(err error) { conn.teamsFailed(err) },
	})
	if err != nil {
		return nil, err
	}
	conn, err = New(c, client, d)
	return conn, err
}

func secret(c adapter.Connection, role string) string {
	return strings.TrimSpace(string(c.Secrets[role]))
}

// Client is the connection's client, which ghapi.Open gives the connection's API
// and pushes; nil when it was opened over something else.
func (c *Conn) Client() *ghclient.Client {
	client, _ := c.api.(*ghclient.Client)
	return client
}

// LastActed is the sha= of the agent's newest marked review on a PR. At first
// sight (a restart with an empty database, or the cutover) it stands in for
// last_version, so a head the agent already reviewed is not reviewed again.
func (c *Conn) LastActed(ctx context.Context, agent string, key core.SubjectKey) (string, error) {
	if key.Kind != ghcore.KindPR {
		return "", nil
	}
	reviews, err := c.api.MarkedReviews(ctx, ghclient.RefOf(key))
	if err != nil {
		return "", err
	}
	for i := len(reviews) - 1; i >= 0; i-- {
		if m := reviews[i].Marker; m.Agent == agent && m.SHA != "" {
			return m.SHA, nil
		}
	}
	return "", nil
}

// comment is the part of an issue comment Acknowledge reads.
type comment struct {
	ID   int64 `json:"id"`
	User *struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// Acknowledge reacts to each matching comment on the PR or issue since since; not
// in manual mode, where every write waits for me.
func (c *Conn) Acknowledge(ctx context.Context, snap core.Snapshot, since time.Time, match *regexp.Regexp, reaction string) (time.Time, error) {
	if c.mode(snap) != ModeAuto {
		return time.Time{}, nil
	}
	ref := ghclient.RefOf(snap.Key())
	path := fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=100&since=%s", ref.Repo, ref.Number,
		url.QueryEscape(since.UTC().Format(time.RFC3339)))
	resp, err := c.api.REST(ctx, ghcore.RESTRequest{Token: ghcore.TokenRead, Method: http.MethodGet, Path: path})
	if err == nil && resp.Status != http.StatusOK {
		err = fmt.Errorf("GitHub answered %d", resp.Status)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("reading comments: %w", err)
	}
	var comments []comment
	if err := json.Unmarshal(resp.Body, &comments); err != nil {
		return time.Time{}, fmt.Errorf("reading comments: %w", err)
	}
	var acked time.Time
	var errs []error
	for _, cm := range comments {
		if cm.User == nil || cm.User.Type == "Bot" || strings.EqualFold(cm.User.Login, c.set.Owner) || !cm.CreatedAt.After(since) {
			continue
		}
		if _, marked := markers.TrailingMarker(cm.Body); marked || !match.MatchString(cm.Body) {
			continue
		}
		body, _ := json.Marshal(map[string]string{"content": reaction})
		resp, err := c.api.REST(ctx, ghcore.RESTRequest{Token: ghcore.TokenWrite, Method: http.MethodPost, Body: body,
			Path: fmt.Sprintf("/repos/%s/issues/comments/%d/reactions", ref.Repo, cm.ID)})
		if err == nil && resp.Status/100 != 2 {
			err = fmt.Errorf("GitHub answered %d", resp.Status)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("reacting to comment %d: %w", cm.ID, err))
			continue
		}
		if cm.CreatedAt.After(acked) {
			acked = cm.CreatedAt
		}
	}
	return acked, errors.Join(errs...)
}

// Do carries out github.dismiss_stale_approvals, the one end action. Like every
// other write it waits for me in manual mode.
func (c *Conn) Do(ctx context.Context, action string, run adapter.Run, snap core.Snapshot) error {
	if action != "github.dismiss_stale_approvals" {
		return fmt.Errorf("unknown end action %s", action)
	}
	if c.mode(snap) != ModeAuto {
		return nil
	}
	return c.dismissStale(ctx, run)
}

// RunVars gives a run's prompt the subject's posting mode as $JINGLES_POSTING.
func (c *Conn) RunVars(snap core.Snapshot) map[string]string {
	return map[string]string{"posting": string(c.mode(snap))}
}

// mode is the posting mode of snap's subject, by its author.
func (c *Conn) mode(snap core.Snapshot) Mode {
	author, _ := snap.CEL()["author"].(string)
	return c.set.Mode(author)
}

// dismissStale dismisses Jingles' own approvals of PR heads older than the run's.
// Each dismissal goes through the audit log under the grant's action, with the
// run's marker, as every write does.
func (c *Conn) dismissStale(ctx context.Context, r adapter.Run) error {
	if c.host == nil {
		return errors.New("dismissing stale approvals: no audit log")
	}
	action := EndActions["github.dismiss_stale_approvals"].Grant
	key := r.Subject
	ref := ghclient.RefOf(key)
	reviews, err := c.api.MarkedReviews(ctx, ref)
	if err != nil {
		return markedAlert(fmt.Errorf("Reading Jingles' approvals of %s failed: %w", key, err))
	}
	link := c.reviewLink(ctx, r.ID)
	var errs []error
	for _, rv := range reviews {
		if rv.State != "APPROVED" || rv.CommitID == r.Version {
			continue
		}
		path := fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d/dismissals", ref.Repo, ref.Number, rv.ID)
		entry := &core.AuditEntry{
			RunID: r.ID, At: c.clock.Now(), Agent: r.Agent, Subject: key, Action: action,
			Method: http.MethodPut, Path: "/" + c.origin + path, Outcome: core.AuditPending,
			Summary: fmt.Sprintf("%s: dismiss approval %d of %s (end action)", action, rv.ID, short(rv.CommitID)),
		}
		if err := c.host.AppendAudit(ctx, entry); err != nil {
			return fmt.Errorf("auditing a dismissal: %w", err)
		}
		m := markers.Marker{Agent: r.Agent, Run: r.ID, Call: entry.Seq, SHA: r.Version}
		msg := markers.WithMarker(fmt.Sprintf("A newer commit (%s) isn't ready to merge yet%s", short(r.Version), link), m)
		body, _ := json.Marshal(map[string]string{"message": msg, "event": "DISMISS"})
		resp, err := c.api.REST(ctx, ghcore.RESTRequest{Token: ghcore.TokenWrite, Method: http.MethodPut, Path: path, Body: body})
		entry.Body, entry.Marker, entry.Outcome = msg, m.String(), core.AuditOK
		switch {
		case err != nil:
			entry.Outcome, entry.Reason = core.AuditUnknown, err.Error()
		case resp.Status/100 != 2:
			entry.Outcome, entry.Status, entry.Reason = core.AuditFailed, resp.Status, fmt.Sprintf("GitHub answered %d", resp.Status)
		default:
			entry.Status = resp.Status
		}
		if err := c.host.SettleAudit(ctx, entry); err != nil {
			errs = append(errs, fmt.Errorf("auditing a dismissal: %w", err))
		}
		if entry.Outcome != core.AuditOK {
			errs = append(errs, &adapter.Alert{Kind: "github", Err: fmt.Errorf("Dismissing a stale approval on %s failed: %s", key, entry.Reason)})
		}
	}
	return errors.Join(errs...)
}

// markedAlert is a failed read of marked reviews, as the alert kind it needs.
func markedAlert(err error) error {
	kind := "github"
	if ghclient.IsForbidden(err) {
		kind = "github_auth"
	}
	return &adapter.Alert{Kind: kind, Err: err}
}

// reviewLink is ": <url>" of the review the run posted, if it posted one.
func (c *Conn) reviewLink(ctx context.Context, runID int64) string {
	entries, err := c.host.RunAudit(ctx, runID)
	if err != nil {
		return ""
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if en := entries[i]; en.Outcome == core.AuditOK && en.ResponseURL != "" {
			return ": " + en.ResponseURL
		}
	}
	return ""
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// mirrorFresh is how long a fetched mirror serves further runs, so the runs one
// engine pass starts on a repo share one fetch.
const mirrorFresh = 10 * time.Second

// Prepare fetches the subject repo's mirror and mounts it read-only, with the
// worktree read/write when the run gets one; jingles-agent-run clones the
// mirror's ref for the subject into it. The run commits as the owner.
func (c *Conn) Prepare(ctx context.Context, run adapter.Run) (adapter.PodPatch, error) {
	if c.deps.Mirrors == nil {
		return adapter.PodPatch{}, errors.New("no mirrors to check out from")
	}
	ref := ghclient.RefOf(run.Subject)
	if err := c.sync(ctx, ref.Repo); err != nil {
		return adapter.PodPatch{}, &adapter.Alert{Kind: "github", Err: fmt.Errorf("Fetching the %s mirror failed: %w", ref.Repo, err)}
	}
	dir := c.deps.Mirrors.Dir(ref.Repo)
	checkout := "HEAD" // an issue starts from the default branch's tip
	if run.Subject.Kind == ghcore.KindPR {
		checkout = fmt.Sprintf("refs/pull/%d/head", ref.Number)
	}
	p := adapter.PodPatch{
		Env:      map[string]string{core.EnvCheckoutSource: dir, core.EnvCheckoutRef: checkout},
		Mounts:   []adapter.Mount{{Source: dir, ReadOnly: true}},
		Identity: Identity(c.set.Owner),
	}
	if run.Worktree != "" {
		p.Env[core.EnvWorktree] = run.Worktree
		p.Mounts = append(p.Mounts, adapter.Mount{Source: run.Worktree})
	}
	return p, nil
}

// Identity is who owner's runs commit as: owner, at GitHub's noreply address.
func Identity(owner string) *core.Identity {
	return &core.Identity{Name: owner, Email: owner + "@users.noreply.github.com"}
}

func (c *Conn) sync(ctx context.Context, repo string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.Now()
	if at, ok := c.synced[repo]; ok && now.Sub(at) < mirrorFresh {
		return nil
	}
	if err := c.deps.Mirrors.Sync(ctx, repo, c.token); err != nil {
		return err
	}
	c.synced[repo] = now
	return nil
}

// Cleanup has nothing to do: mirrors are shared, and the core removes the
// worktree it keeps.
func (c *Conn) Cleanup(context.Context, adapter.Run) error { return nil }

// Tick follows review delivery's pending drafts.
func (c *Conn) Tick(ctx context.Context) error {
	u := c.reviews()
	if u == nil {
		return nil
	}
	if err := u.Tick(ctx); err != nil {
		return &adapter.Alert{Kind: "review_delivery", Err: fmt.Errorf("Review delivery failed: %w", err)}
	}
	return nil
}

// Reconcile settles the review deliveries a crash left.
func (c *Conn) Reconcile(ctx context.Context) error {
	u := c.reviews()
	if u == nil {
		return nil
	}
	if err := u.Reconcile(ctx); err != nil {
		return fmt.Errorf("reconciling review delivery: %w", err)
	}
	return nil
}

func (c *Conn) reviews() adapter.Upkeep {
	if c.deps.Reviews == nil {
		return nil
	}
	return c.deps.Reviews(c.api)
}

// MaxComment is the longest alert Notify comments, in bytes: under GitHub's
// 65536-character comment limit.
const MaxComment = 65000

// Notify comments text, cut to MaxComment, on issue `to` (owner/repo#number)
// with the write token: the alert sink's GitHub destination.
func (c *Conn) Notify(ctx context.Context, to, text string) error {
	ref, err := ghclient.ParseRef(to)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"body": adapter.FitMessage(text, MaxComment)})
	resp, err := c.api.REST(ctx, ghcore.RESTRequest{
		Token: ghcore.TokenWrite, Method: http.MethodPost, Body: body,
		Path: fmt.Sprintf("/repos/%s/issues/%d/comments", ref.Repo, ref.Number),
	})
	if err != nil {
		return err
	}
	if resp.Status/100 != 2 {
		return fmt.Errorf("commenting on %s: HTTP %d", to, resp.Status)
	}
	return nil
}
