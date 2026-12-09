package ghclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/markers"
)

// TeamsTTL is how long my team memberships are cached.
const TeamsTTL = 24 * time.Hour

// SnapshotOptions are an agent's watch settings that change a snapshot. They only
// affect PRs.
type SnapshotOptions struct {
	// IgnoreChecks are check names CI state leaves out (review.ignore_checks).
	IgnoreChecks []string
	// IncludeTeams counts review requests of my teams as requests of me
	// (review.include_team_requests).
	IncludeTeams bool
}

// The REST shapes the snapshots read. A null user is a deleted account.
type user struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

func (u *user) login() string {
	if u == nil {
		return "ghost"
	}
	return u.Login
}

func (u *user) bot() bool {
	return u != nil && (u.Type == "Bot" || strings.HasSuffix(u.Login, "[bot]"))
}

type label struct {
	Name string `json:"name"`
}

func labelNames(ls []label) []string {
	var out []string
	for _, l := range ls {
		if l.Name != "" {
			out = append(out, l.Name)
		}
	}
	return out
}

type pull struct {
	NodeID    string     `json:"node_id"`
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	User      *user      `json:"user"`
	State     string     `json:"state"`
	Draft     bool       `json:"draft"`
	MergedAt  *time.Time `json:"merged_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	Mergeable *bool      `json:"mergeable"`
	// The diff's size; only a single pull's read has them.
	Additions    int `json:"additions"`
	Deletions    int `json:"deletions"`
	ChangedFiles int `json:"changed_files"`
	Head         struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Labels             []label `json:"labels"`
	RequestedReviewers []*user `json:"requested_reviewers"`
	RequestedTeams     []struct {
		Slug string `json:"slug"`
	} `json:"requested_teams"`
	UpdatedAt time.Time `json:"updated_at"`
}

type review struct {
	ID          int64      `json:"id"`
	NodeID      string     `json:"node_id"`
	User        *user      `json:"user"`
	Body        string     `json:"body"`
	State       string     `json:"state"`
	CommitID    string     `json:"commit_id"`
	SubmittedAt *time.Time `json:"submitted_at"` // null while pending
	HTMLURL     string     `json:"html_url"`
}

// comment is an issue comment or an inline review comment.
type comment struct {
	ID       int64     `json:"id"`
	NodeID   string    `json:"node_id"`
	User     *user     `json:"user"`
	Body     string    `json:"body"`
	Created  time.Time `json:"created_at"`
	HTMLURL  string    `json:"html_url"`
	ReviewID int64     `json:"pull_request_review_id"` // inline comments only
	// Reactions is GitHub's rollup: a count per content, plus url and total_count.
	Reactions map[string]any `json:"reactions"`
}

// mentionRE finds @logins the way GitHub links them: not inside a word, a path,
// or inline code.
var mentionRE = regexp.MustCompile("(?:^|[^\\w`/])@([A-Za-z0-9][A-Za-z0-9-]{0,38})\\b")

// mentions are the logins text mentions, once each, leaving out me.
func (c *Client) mentions(text string) []string {
	var out []string
	for _, m := range mentionRE.FindAllStringSubmatch(text, -1) {
		login := m[1]
		dup := slices.ContainsFunc(out, func(s string) bool { return strings.EqualFold(s, login) })
		if !dup && !strings.EqualFold(login, c.owner) {
			out = append(out, login)
		}
	}
	return out
}

// mentionsMe reports whether text @-mentions me.
func (c *Client) mentionsMe(text string) bool {
	for _, m := range mentionRE.FindAllStringSubmatch(text, -1) {
		if strings.EqualFold(m[1], c.owner) {
			return true
		}
	}
	return false
}

// bodyHash is a short hash of an issue's body, as today's issue watcher keeps.
func bodyHash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:8])
}

type timelineEvent struct {
	Event             string    `json:"event"`
	CreatedAt         time.Time `json:"created_at"`
	RequestedReviewer *user     `json:"requested_reviewer"`
	RequestedTeam     *struct {
		Slug string `json:"slug"`
	} `json:"requested_team"`
}

// mine reports whether u is me.
func (c *Client) mine(u *user) bool { return u != nil && strings.EqualFold(u.Login, c.owner) }

// marker is the Jingles marker of a body I posted, as policy's marked() reads it:
// only api-proxy writes markers, and Jingles posts as me.
func (c *Client) marker(u *user, body string) (markers.Marker, bool) {
	if !c.mine(u) {
		return markers.Marker{}, false
	}
	return markers.TrailingMarker(body)
}

// Snapshot snapshots the subject of the given kind.
func (c *Client) Snapshot(ctx context.Context, kind core.SubjectKind, key Ref, opts SnapshotOptions) (core.Snapshot, error) {
	switch kind {
	case ghcore.KindPR:
		return c.PRSnapshot(ctx, key, opts)
	case ghcore.KindIssue:
		return c.IssueSnapshot(ctx, key)
	}
	return nil, fmt.Errorf("github: unknown subject kind %q", kind)
}

// PRSnapshot reads the PR, its reviews, comments, timeline, and CI as DESIGN 4.1
// and 4.3 describe them.
func (c *Client) PRSnapshot(ctx context.Context, key Ref, opts SnapshotOptions) (*PR, error) {
	tok := c.snapToken
	base := fmt.Sprintf("/repos/%s", key.Repo)
	num := fmt.Sprintf("/%d", key.Number)
	var p pull
	if err := c.Get(ctx, tok, base+"/pulls"+num, &p); err != nil {
		return nil, err
	}
	reviews, err := GetAll[review](ctx, c, tok, base+"/pulls"+num+"/reviews?per_page=100", "")
	if err != nil {
		return nil, err
	}
	comments, err := GetAll[comment](ctx, c, tok, base+"/issues"+num+"/comments?per_page=100", "")
	if err != nil {
		return nil, err
	}
	inline, err := GetAll[comment](ctx, c, tok, base+"/pulls"+num+"/comments?per_page=100", "")
	if err != nil {
		return nil, err
	}
	timeline, err := GetAll[timelineEvent](ctx, c, tok, base+"/issues"+num+"/timeline?per_page=100", "")
	if err != nil {
		return nil, err
	}
	ci, err := c.headCI(ctx, key.Repo, p.Head.SHA, opts.IgnoreChecks)
	if err != nil {
		return nil, err
	}
	var teams []string
	if opts.IncludeTeams {
		if teams, err = c.Teams(ctx); err != nil {
			return nil, err
		}
	}

	pr := &PR{
		Origin:      c.origin,
		Repo:        key.Repo,
		Number:      key.Number,
		NodeID:      p.NodeID,
		Title:       p.Title,
		AuthorLogin: p.User.login(),
		HeadSHA:     p.Head.SHA,
		HeadRef:     p.Head.Ref,
		Base:        p.Base.Ref,
		State:       p.State,
		Draft:       p.Draft,
		Mergeable:   mergeable(p.Mergeable),
		Additions:   p.Additions,
		Deletions:   p.Deletions,
		Files:       p.ChangedFiles,
		CI:          ci,
		Labels:      labelNames(p.Labels),
		UpdatedAt:   p.UpdatedAt.UTC(),
	}
	if p.MergedAt != nil {
		pr.State = "merged"
	}
	if p.ClosedAt != nil {
		pr.ClosedAt = p.ClosedAt.UTC()
	}
	if p.Head.Repo != nil { // nil when the fork was deleted
		pr.HeadRepo = p.Head.Repo.FullName
	}
	pr.RequestedNow, pr.RequestedEver, pr.LastRequestedAt = c.requests(&p, timeline, key.Repo, teams)
	pr.HumanActivityAt, pr.MentionedAt = c.prHumanActivity(reviews, comments, inline)
	return pr, nil
}

// PRMoved reports whether the open PR reads otherwise than prev, its snapshot:
// another head or updated_at (a push, edit, or close), or a known mergeable that
// differs, as when its base moved. It is one conditional read of the pull, where
// a snapshot takes many.
func (c *Client) PRMoved(ctx context.Context, prev *PR) (bool, error) {
	var p pull
	if err := c.Get(ctx, c.snapToken, fmt.Sprintf("/repos/%s/pulls/%d", prev.Repo, prev.Number), &p); err != nil {
		return false, err
	}
	m := mergeable(p.Mergeable)
	return p.Head.SHA != prev.HeadSHA || !p.UpdatedAt.Equal(prev.UpdatedAt) || (m != "UNKNOWN" && m != prev.Mergeable), nil
}

// mergeable maps REST's mergeable to GraphQL's words; null means GitHub is still
// computing it.
func mergeable(m *bool) string {
	switch {
	case m == nil:
		return "UNKNOWN"
	case *m:
		return "MERGEABLE"
	}
	return "CONFLICTING"
}

// requests says whether my review is requested now (pending, of me or one of
// teams) and was ever (also the timeline's review_requested events, which outlive
// GitHub dropping me from the pending reviewers once I review), and when the
// newest such request was made. Team slugs are "org/slug" in the repo's owner.
func (c *Client) requests(p *pull, timeline []timelineEvent, repo string, teams []string) (now, ever bool, last time.Time) {
	org, _, _ := strings.Cut(repo, "/")
	mine := map[string]bool{}
	for _, t := range teams {
		mine[strings.ToLower(t)] = true
	}
	myTeam := func(slug string) bool { return mine[strings.ToLower(org+"/"+slug)] }
	for _, u := range p.RequestedReviewers {
		now = now || c.mine(u)
	}
	for _, t := range p.RequestedTeams {
		now = now || myTeam(t.Slug)
	}
	for _, e := range timeline {
		if e.Event != "review_requested" {
			continue
		}
		forMe := false
		if e.RequestedTeam != nil {
			forMe = myTeam(e.RequestedTeam.Slug)
		} else {
			forMe = c.mine(e.RequestedReviewer)
		}
		if forMe {
			ever = true
			if e.CreatedAt.After(last) {
				last = e.CreatedAt.UTC()
			}
		}
	}
	return now, ever || now, last
}

// prHumanActivity is the newest submitted review, comment, or inline comment that
// neither Jingles (a marker, or an inline comment of a marked review) nor a bot
// posted, and the newest of those that someone other than me posted mentioning
// me. My own unmarked comments count as activity.
func (c *Client) prHumanActivity(reviews []review, comments, inline []comment) (newest, mentioned time.Time) {
	note := func(u *user, at time.Time, body string) {
		if u.bot() {
			return
		}
		if at.After(newest) {
			newest = at.UTC()
		}
		if at.After(mentioned) && !c.mine(u) && c.mentionsMe(body) {
			mentioned = at.UTC()
		}
	}
	markedReview := map[int64]bool{}
	for _, r := range reviews {
		if _, ok := c.marker(r.User, r.Body); ok {
			markedReview[r.ID] = true
			continue
		}
		if r.SubmittedAt != nil { // a pending review is not activity yet
			note(r.User, *r.SubmittedAt, r.Body)
		}
	}
	for _, cm := range comments {
		if _, ok := c.marker(cm.User, cm.Body); !ok {
			note(cm.User, cm.Created, cm.Body)
		}
	}
	for _, cm := range inline {
		if _, ok := c.marker(cm.User, cm.Body); !ok && !markedReview[cm.ReviewID] {
			note(cm.User, cm.Created, cm.Body)
		}
	}
	return newest, mentioned
}

// IssueSnapshot reads the issue and its comments.
func (c *Client) IssueSnapshot(ctx context.Context, key Ref) (*Issue, error) {
	tok := c.snapToken
	path := fmt.Sprintf("/repos/%s/issues/%d", key.Repo, key.Number)
	var is struct {
		NodeID      string          `json:"node_id"`
		Title       string          `json:"title"`
		Body        string          `json:"body"`
		User        *user           `json:"user"`
		State       string          `json:"state"`
		StateReason string          `json:"state_reason"`
		Labels      []label         `json:"labels"`
		Assignees   []*user         `json:"assignees"`
		PullRequest json.RawMessage `json:"pull_request"`
		CreatedAt   time.Time       `json:"created_at"`
		UpdatedAt   time.Time       `json:"updated_at"`
		ClosedAt    *time.Time      `json:"closed_at"`
		ClosedBy    *user           `json:"closed_by"`
	}
	if err := c.Get(ctx, tok, path, &is); err != nil {
		return nil, err
	}
	if is.PullRequest != nil {
		return nil, fmt.Errorf("github: %s is a pull request, not an issue", key)
	}
	comments, err := GetAll[comment](ctx, c, tok, path+"/comments?per_page=100", "")
	if err != nil {
		return nil, err
	}
	out := &Issue{
		Origin:      c.origin,
		Repo:        key.Repo,
		Number:      key.Number,
		NodeID:      is.NodeID,
		Title:       is.Title,
		AuthorLogin: is.User.login(),
		State:       is.State,
		StateReason: is.StateReason,
		Labels:      labelNames(is.Labels),
		BodyHash:    bodyHash(is.Body),
		CreatedAt:   is.CreatedAt.UTC(),
		UpdatedAt:   is.UpdatedAt.UTC(),
	}
	if is.ClosedAt != nil && is.State == "closed" {
		out.ClosedAt, out.ClosedBy = is.ClosedAt.UTC(), is.ClosedBy.login()
	}
	for _, u := range is.Assignees {
		out.Assignees = append(out.Assignees, u.login())
	}
	for _, cm := range comments {
		m, marked := c.marker(cm.User, cm.Body)
		if !marked && !cm.User.bot() && cm.Created.After(out.HumanActivityAt) {
			out.HumanActivityAt = cm.Created.UTC()
		}
		who := c.mentions(cm.Body)
		if !marked || len(who) == 0 {
			continue
		}
		if prev, ok := out.Asks[m.Agent]; ok && prev.CreatedAt.After(cm.Created) {
			continue
		}
		if out.Asks == nil {
			out.Asks = map[string]Ask{}
		}
		out.Asks[m.Agent] = Ask{CommentID: cm.ID, Mentions: who, CreatedAt: cm.Created.UTC(), Reactions: reactionCounts(cm.Reactions)}
	}
	return out, nil
}

// reactionCounts reads a reaction rollup's count per content.
func reactionCounts(rollup map[string]any) map[string]int {
	out := map[string]int{}
	for _, c := range ReactionContents {
		if n, ok := rollup[c].(float64); ok && n > 0 {
			out[c] = int(n)
		}
	}
	return out
}

// TeamsRetry is how long a failed team list refresh waits before the next try.
const TeamsRetry = 5 * time.Minute

// Teams is my team memberships as "org/slug", read with the teams token and cached
// for TeamsTTL. A failed refresh keeps the last good list (empty before the first)
// and is reported to Options.OnTeamsError, as today; it is retried after
// TeamsRetry rather than on every snapshot.
func (c *Client) Teams(ctx context.Context) ([]string, error) {
	c.mu.Lock()
	now := c.clock.Now()
	fresh := !c.teamsAt.IsZero() && now.Sub(c.teamsAt) < TeamsTTL
	if fresh || now.Before(c.teamsRetry) {
		defer c.mu.Unlock()
		return slices.Clone(c.teams), nil
	}
	c.mu.Unlock()
	type team struct {
		Slug string `json:"slug"`
		Org  struct {
			Login string `json:"login"`
		} `json:"organization"`
	}
	list, err := GetAll[team](ctx, c, c.teamToken, "/user/teams?per_page=100", "")
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		c.mu.Lock()
		c.teamsRetry = c.clock.Now().Add(TeamsRetry)
		teams := slices.Clone(c.teams)
		c.mu.Unlock()
		c.teamsErr(fmt.Errorf("refreshing my teams (keeping the last good list): %w", err))
		return teams, nil
	}
	teams := make([]string, 0, len(list))
	for _, t := range list {
		teams = append(teams, t.Org.Login+"/"+t.Slug)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.teams, c.teamsAt, c.teamsRetry = teams, c.clock.Now(), time.Time{}
	return slices.Clone(teams), nil
}
