// Package ghclient is the engine's GitHub client: the ghcore.GitHub transport (tokens,
// conditional GETs, rate-limit waits), pagination and GraphQL helpers, the per-repo
// change listing, and the pr and issue snapshots the engine watches.
package ghclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

const (
	DefaultBaseURL = "https://api.github.com"
	// DefaultOrigin is the connection a deploy had before connections, which
	// existing subject keys name.
	DefaultOrigin = "github"
	// DefaultMaxWait: a longer rate-limit wait fails the call; the next cycle retries.
	DefaultMaxWait = 15 * time.Minute

	jsonMedia     = "application/vnd.github+json"
	apiVersion    = "2022-11-28"
	userAgent     = "jingles-engine"
	maxAttempts   = 4
	maxBodyBytes  = 64 << 20
	maxCacheItems = 5000
	maxCachedBody = 4 << 20
)

// Tokens are Jingles' GitHub tokens. Public may be empty: public reads are then
// anonymous.
type Tokens struct {
	Write  string
	Read   string
	Public string
}

// Options configure a Client. Only Owner is required.
type Options struct {
	Owner string // my login: whose marked comments are Jingles' and whose requests count
	// Origin is the connection the client reads for, which its snapshots' keys
	// name; default DefaultOrigin.
	Origin  string
	Tokens  Tokens
	BaseURL string       // default DefaultBaseURL; tests point it at httptest
	HTTP    *http.Client // default one with a 30s timeout
	Clock   core.Clock   // default the system clock
	// Sleep waits out rate limits and retry backoff; tests replace it.
	Sleep   func(ctx context.Context, d time.Duration) error
	MaxWait time.Duration // default DefaultMaxWait
	// SnapshotToken is the token listings, snapshots, and the marker helpers read
	// with; TeamsToken the one /user/teams is read with (it needs Organization
	// members read). Both default to TokenRead: the caller decides to use another.
	SnapshotToken ghcore.Token
	TeamsToken    ghcore.Token
	// OnTeamsError hears of a failed team list refresh. The snapshot goes on with
	// the last good list, as today, so a missing Organization members permission
	// never stops reviews.
	OnTeamsError func(error)
}

// Client implements ghcore.GitHub and the engine's reads on top of it. It is safe
// for concurrent use.
type Client struct {
	owner     string
	origin    string
	tokens    Tokens
	base      string
	http      *http.Client
	clock     core.Clock
	sleep     func(context.Context, time.Duration) error
	maxWait   time.Duration
	snapToken ghcore.Token
	teamToken ghcore.Token

	cache etagCache

	mu         sync.Mutex
	listed     map[string]map[int]listEntry // by kind and repo: the last listing
	teams      []string
	teamsAt    time.Time
	teamsRetry time.Time // after a failed refresh, the next try
	teamsErr   func(error)
}

var _ ghcore.GitHub = (*Client)(nil)

// New makes a Client.
func New(o Options) (*Client, error) {
	if o.Owner == "" {
		return nil, errors.New("github: owner is required")
	}
	c := &Client{
		owner:     o.Owner,
		origin:    o.Origin,
		tokens:    o.Tokens,
		base:      strings.TrimRight(o.BaseURL, "/"),
		clock:     o.Clock,
		sleep:     o.Sleep,
		maxWait:   o.MaxWait,
		snapToken: o.SnapshotToken,
		teamToken: o.TeamsToken,
		teamsErr:  o.OnTeamsError,
		cache:     etagCache{entries: map[string]*cached{}},
		listed:    map[string]map[int]listEntry{},
	}
	if c.base == "" {
		c.base = DefaultBaseURL
	}
	if c.origin == "" {
		c.origin = DefaultOrigin
	}
	if !strings.HasPrefix(c.base, "http://") && !strings.HasPrefix(c.base, "https://") {
		return nil, fmt.Errorf("github: base URL %q is not http(s)", o.BaseURL)
	}
	hc := http.Client{Timeout: 30 * time.Second}
	if o.HTTP != nil {
		hc = *o.HTTP
	}
	// Redirects come back to the caller: log downloads redirect to signed storage
	// URLs that only the caller knows whether to follow.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.http = &hc
	if c.clock == nil {
		c.clock = core.SystemClock{}
	}
	if c.sleep == nil {
		c.sleep = sleepContext
	}
	if c.maxWait == 0 {
		c.maxWait = DefaultMaxWait
	}
	if c.snapToken == "" {
		c.snapToken = ghcore.TokenRead
	}
	if c.teamToken == "" {
		c.teamToken = ghcore.TokenRead
	}
	if c.teamsErr == nil {
		c.teamsErr = func(error) {}
	}
	return c, nil
}

// Owner is the login the client treats as me.
func (c *Client) Owner() string { return c.owner }

// REST sends one REST call. A GET without its own If-None-Match is conditional:
// a 304 answers with the cached 200, so an unchanged resource costs no rate limit.
// Redirects are returned, not followed.
func (c *Client) REST(ctx context.Context, req ghcore.RESTRequest) (*ghcore.Response, error) {
	resp, _, err := c.rest(ctx, req)
	return resp, err
}

// rest is REST that also reports whether the answer came from the cache on a 304.
func (c *Client) rest(ctx context.Context, req ghcore.RESTRequest) (*ghcore.Response, bool, error) {
	if !strings.HasPrefix(req.Path, "/") || strings.HasPrefix(req.Path, "//") {
		return nil, false, fmt.Errorf("github: path %q is not relative to the API root", req.Path)
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	hdr := req.Header.Clone()
	if hdr == nil {
		hdr = http.Header{}
	}
	if hdr.Get("Accept") == "" {
		hdr.Set("Accept", jsonMedia)
	}
	// Only plain GETs are cached: other headers (a caller's own If-None-Match, say)
	// could change the answer without changing the key.
	var key string
	var hit *cached
	if method == http.MethodGet && len(hdr) == 1 {
		key = string(req.Token) + " " + hdr.Get("Accept") + " " + req.Path
		if hit = c.cache.get(key); hit != nil {
			hdr.Set("If-None-Match", hit.etag)
		}
	}
	resp, err := c.send(ctx, req.Token, method, req.Path, req.Body, hdr)
	if err != nil || key == "" {
		return resp, false, err
	}
	if resp.Status == http.StatusNotModified && hit != nil {
		return hit.response(), true, nil
	}
	if etag := resp.Header.Get("ETag"); resp.Status == http.StatusOK && etag != "" {
		c.cache.put(key, &cached{etag: etag, header: resp.Header.Clone(), body: bytes.Clone(resp.Body)})
	}
	return resp, false, nil
}

// GraphQL sends one GraphQL call. GitHub reports query errors in a 200's body,
// which Query turns into a *GraphQLError.
func (c *Client) GraphQL(ctx context.Context, req ghcore.GraphQLRequest) (*ghcore.Response, error) {
	body, err := json.Marshal(map[string]any{"query": req.Query, "variables": req.Variables})
	if err != nil {
		return nil, fmt.Errorf("github: GraphQL variables: %w", err)
	}
	hdr := http.Header{"Accept": {"application/json"}}
	return c.send(ctx, req.Token, http.MethodPost, "/graphql", body, hdr)
}

// send makes the call, waiting out rate limits (any method) and retrying 5xx and
// transport errors (GET only, since a POST may have landed). A wait that would
// pass ctx's deadline fails the call at once.
func (c *Client) send(ctx context.Context, token ghcore.Token, method, path string, body []byte, hdr http.Header) (*ghcore.Response, error) {
	auth, err := c.auth(token)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		last := attempt == maxAttempts-1
		resp, err := c.do(ctx, method, path, body, hdr, auth)
		var wait time.Duration
		switch {
		case err != nil:
			if ctx.Err() != nil || method != http.MethodGet || last {
				return nil, fmt.Errorf("github: %s %s: %w", method, path, err)
			}
			wait = backoff(attempt)
		case c.rateLimited(resp, &wait):
			if last || wait > c.maxWait {
				return nil, &RateLimitError{Method: method, Path: path, Status: resp.Status, Wait: wait}
			}
		case resp.Status >= 500 && method == http.MethodGet && !last:
			wait = backoff(attempt)
		default:
			return resp, nil
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait {
			return nil, fmt.Errorf("github: %s %s: waiting %s would pass the deadline: %w", method, path, wait.Round(time.Second), context.DeadlineExceeded)
		}
		if err := c.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, hdr http.Header, auth string) (*ghcore.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header = hdr.Clone()
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBodyBytes {
		return nil, fmt.Errorf("response over %d bytes", maxBodyBytes)
	}
	return &ghcore.Response{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}

// auth is the secret for token, "" for an anonymous public read.
func (c *Client) auth(t ghcore.Token) (string, error) {
	var s string
	switch t {
	case ghcore.TokenWrite:
		s = c.tokens.Write
	case ghcore.TokenRead:
		s = c.tokens.Read
	case ghcore.TokenPublic:
		return c.tokens.Public, nil
	default:
		return "", fmt.Errorf("github: unknown token %q", t)
	}
	if s == "" {
		return "", fmt.Errorf("github: no %s token configured", t)
	}
	return s, nil
}

// rateLimited reports whether resp is a primary or secondary rate limit, and sets
// how long to wait before trying again.
func (c *Client) rateLimited(resp *ghcore.Response, wait *time.Duration) bool {
	if resp.Status != http.StatusForbidden && resp.Status != http.StatusTooManyRequests {
		return false
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		secs, err := strconv.ParseFloat(ra, 64)
		if err != nil || secs < 0 {
			secs = 60
		}
		*wait = time.Duration(secs * float64(time.Second))
		return true
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		reset, _ := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
		*wait = max(time.Unix(reset, 0).Sub(c.clock.Now()), 0) + time.Second
		return true
	}
	if resp.Status == http.StatusTooManyRequests {
		*wait = time.Minute
		return true
	}
	return false // a 403 that is not a rate limit: the token lacks access
}

func backoff(attempt int) time.Duration { return time.Second << attempt }

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// etagCache holds GET answers by token, Accept, and path. It lives in memory, as
// today: after a restart every resource is fetched once.
type etagCache struct {
	mu      sync.Mutex
	entries map[string]*cached
}

type cached struct {
	etag   string
	header http.Header
	body   []byte
}

func (e *cached) response() *ghcore.Response {
	return &ghcore.Response{Status: http.StatusOK, Header: e.header.Clone(), Body: bytes.Clone(e.body)}
}

func (c *etagCache) get(key string) *cached {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries[key]
}

func (c *etagCache) put(key string, e *cached) {
	if len(e.body) > maxCachedBody {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; !ok && len(c.entries) >= maxCacheItems {
		for k := range c.entries { // evict any one: a miss only costs a refetch
			delete(c.entries, k)
			break
		}
	}
	c.entries[key] = e
}

// StatusError is a non-2xx answer to a call that needed success. Message is
// GitHub's short message, never the whole body.
type StatusError struct {
	Method  string
	Path    string
	Status  int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("github: %s %s: %d %s", e.Method, e.Path, e.Status, e.Message)
}

// Forbidden reports a 401 or 403: the token is bad or lacks access. Rate-limit
// 403s are RateLimitErrors instead.
func (e *StatusError) Forbidden() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
}

func statusError(method, path string, r *ghcore.Response) error {
	var body struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(r.Body, &body)
	msg := body.Message
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return &StatusError{Method: method, Path: path, Status: r.Status, Message: msg}
}

// IsForbidden reports whether err is a 401 or 403 StatusError.
func IsForbidden(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Forbidden()
}

// IsNotFound reports whether err is a 404 StatusError.
func IsNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == http.StatusNotFound
}

// RateLimitError is a rate limit that lasted past the last attempt or would take
// longer than the client's MaxWait to clear.
type RateLimitError struct {
	Method string
	Path   string
	Status int
	Wait   time.Duration // how long GitHub asked us to wait
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("github: %s %s: rate limited (%d), retry in %s", e.Method, e.Path, e.Status, e.Wait.Round(time.Second))
}

// GraphQLError is a GraphQL answer that carries errors.
type GraphQLError struct {
	Messages []string
}

func (e *GraphQLError) Error() string {
	return "github: GraphQL: " + strings.Join(e.Messages, "; ")
}

// Origin is the connection the client reads for.
func (c *Client) Origin() string { return c.origin }
