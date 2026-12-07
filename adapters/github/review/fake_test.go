package review

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/markers"
)

const (
	owner = "jgchn"
	repo  = "inference-sim/inference-sim"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	sha = strings.Repeat("a", 40)
	key = ghclient.Key("github", ghcore.KindPR, repo, 7)
)

// What the fake does with the next create.
const (
	createOK      = ""
	createRefuse  = "refuse"   // 422, as for a comment line outside the diff
	createLand502 = "land-502" // created, then a 502: the outcome looks unknown
	createLost502 = "lost-502" // a 502 and nothing created
	createDrop    = "drop"     // created, then the connection dropped
)

type fakeReview struct {
	ID       int64
	Login    string
	Body     string
	State    string
	CommitID string
	Comments []map[string]any
}

func (r *fakeReview) json() map[string]any {
	return map[string]any{
		"id": r.ID, "node_id": fmt.Sprintf("PRR_%d", r.ID), "user": map[string]any{"login": r.Login},
		"body": r.Body, "state": r.State, "commit_id": r.CommitID,
		"html_url": fmt.Sprintf("https://github.com/%s/pull/7#pullrequestreview-%d", repo, r.ID),
	}
}

// fakeHub is a GitHub that keeps one PR's reviews. Like GitHub, it lists a
// pending review only to its author: here, to the write token.
type fakeHub struct {
	t         *testing.T
	srv       *httptest.Server
	mu        sync.Mutex
	prState   string
	reviews   []*fakeReview
	nextID    int64
	onCreate  []string // one entry per create, then createOK
	listFails bool
	files     []string // the PR's diff
	filesFail bool
	calls     []string
	payloads  []map[string]any
}

var (
	reviewsRE = regexp.MustCompile(`^/repos/` + repo + `/pulls/7/reviews$`)
	reviewRE  = regexp.MustCompile(`^/repos/` + repo + `/pulls/7/reviews/(\d+)(/comments|/events)?$`)
)

func newHub(t *testing.T) *fakeHub {
	h := &fakeHub{t: t, prState: "open", nextID: 1, files: []string{"a.go", "b.go", "c.go"}}
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHub) client(t *testing.T) *ghclient.Client {
	c, err := ghclient.New(ghclient.Options{
		Owner: owner, Tokens: ghclient.Tokens{Write: "w", Read: "r"}, BaseURL: h.srv.URL,
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// add puts a review on the PR as if someone made it there.
func (h *fakeHub) add(login, body, state string) *fakeReview {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := &fakeReview{ID: h.nextID, Login: login, Body: body, State: state, CommitID: sha}
	h.nextID++
	h.reviews = append(h.reviews, r)
	return r
}

func (h *fakeHub) pending() []*fakeReview {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []*fakeReview
	for _, r := range h.reviews {
		if r.State == "PENDING" {
			out = append(out, r)
		}
	}
	return out
}

func (h *fakeHub) called(prefix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, c := range h.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (h *fakeHub) find(id int64) *fakeReview {
	for _, r := range h.reviews {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, r.Method+" "+r.URL.Path)
	write := r.Header.Get("Authorization") == "Bearer w"
	if r.Method != http.MethodGet && !write {
		reply(w, http.StatusForbidden, map[string]any{"message": "read token cannot write"})
		return
	}
	switch p := r.URL.Path; {
	case p == "/repos/"+repo+"/pulls/7" && r.Method == http.MethodGet:
		reply(w, http.StatusOK, map[string]any{"state": h.prState})
	case p == "/repos/"+repo+"/pulls/7/files" && r.Method == http.MethodGet:
		if h.filesFail {
			reply(w, http.StatusInternalServerError, map[string]any{"message": "down"})
			return
		}
		out := []any{}
		for _, f := range h.files {
			out = append(out, map[string]any{"filename": f})
		}
		reply(w, http.StatusOK, out)
	case reviewsRE.MatchString(p) && r.Method == http.MethodGet:
		if h.listFails {
			reply(w, http.StatusInternalServerError, map[string]any{"message": "down"})
			return
		}
		out := []any{}
		for _, rv := range h.reviews {
			if rv.State != "PENDING" || (write && rv.Login == owner) {
				out = append(out, rv.json())
			}
		}
		reply(w, http.StatusOK, out)
	case reviewsRE.MatchString(p) && r.Method == http.MethodPost:
		h.create(w, r)
	case reviewRE.MatchString(p):
		m := reviewRE.FindStringSubmatch(p)
		id, _ := strconv.ParseInt(m[1], 10, 64)
		rv := h.find(id)
		if rv == nil || (rv.State == "PENDING" && !write) {
			reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
			return
		}
		switch {
		case m[2] == "" && r.Method == http.MethodGet:
			reply(w, http.StatusOK, rv.json())
		case m[2] == "" && r.Method == http.MethodDelete:
			if rv.State != "PENDING" {
				reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "Can not delete a non-pending review"})
				return
			}
			h.reviews = removeReview(h.reviews, id)
			reply(w, http.StatusOK, rv.json())
		case m[2] == "/comments" && r.Method == http.MethodGet:
			reply(w, http.StatusOK, rv.Comments)
		case m[2] == "/events" && r.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			rv.State, rv.Body = states[body["event"].(string)], body["body"].(string)
			reply(w, http.StatusOK, rv.json())
		default:
			reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		}
	default:
		h.t.Errorf("unexpected %s %s", r.Method, p)
		reply(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
	}
}

var states = map[string]string{"COMMENT": "COMMENTED", "APPROVE": "APPROVED", "": "PENDING"}

func (h *fakeHub) create(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		h.t.Errorf("create body: %v", err)
	}
	h.payloads = append(h.payloads, body)
	how := createOK
	if len(h.onCreate) > 0 {
		how, h.onCreate = h.onCreate[0], h.onCreate[1:]
	}
	switch how {
	case createRefuse:
		reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "Unprocessable Entity", "errors": []any{"Line could not be resolved"}})
		return
	case createLost502:
		reply(w, http.StatusBadGateway, map[string]any{"message": "Server Error"})
		return
	}
	for _, c := range body["comments"].([]any) {
		if !slices.Contains(h.files, c.(map[string]any)["path"].(string)) {
			reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "Unprocessable Entity", "errors": []any{"Path could not be resolved"}})
			return
		}
	}
	event, _ := body["event"].(string)
	state := states[event]
	// GitHub refuses any new review, submitted or not, while I have one pending:
	// found on the cluster, where an auto-mode review hit a stale pending one.
	for _, rv := range h.reviews {
		if rv.State == "PENDING" && rv.Login == owner {
			reply(w, http.StatusUnprocessableEntity, map[string]any{"message": "Unprocessable Entity", "errors": []any{"User can only have one pending review per pull request"}})
			return
		}
	}
	rv := &fakeReview{ID: h.nextID, Login: owner, Body: body["body"].(string), State: state, CommitID: body["commit_id"].(string)}
	h.nextID++
	for _, c := range body["comments"].([]any) {
		rv.Comments = append(rv.Comments, c.(map[string]any))
	}
	h.reviews = append(h.reviews, rv)
	switch how {
	case createLand502:
		reply(w, http.StatusBadGateway, map[string]any{"message": "Server Error"})
	case createDrop:
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	default:
		reply(w, http.StatusOK, rv.json())
	}
}

func removeReview(rs []*fakeReview, id int64) []*fakeReview {
	var out []*fakeReview
	for _, r := range rs {
		if r.ID != id {
			out = append(out, r)
		}
	}
	return out
}

// env is a Delivery over a fake GitHub and a fake Host, with one reviewer run.
type env struct {
	hub   *fakeHub
	host  *adaptertest.Host
	d     *Delivery
	run   *core.Run
	clock *core.FakeClock
}

func newEnv(t *testing.T) *env {
	t.Helper()
	run := &core.Run{ID: 1, Agent: "pr-reviewer", Subject: key, Trigger: "new_code",
		Version: sha, Status: core.RunRunning, CreatedAt: t0}
	host := adaptertest.NewHost()
	host.AddRun(run)
	e := &env{hub: newHub(t), host: host, run: run, clock: core.NewFakeClock(t0)}
	e.d = &Delivery{Host: host, GitHub: e.hub.client(t), Clock: e.clock}
	return e
}

// comment is an inline comment as an agent sends it.
func comment(path string, line int, body string) map[string]any {
	return map[string]any{"path": path, "line": int64(line), "side": "RIGHT", "body": body}
}

// deliver hands Deliver a review the way api-proxy does: with a pending audit
// entry whose seq numbers the marker, and every body marked.
func (e *env) deliver(t *testing.T, mode ghadapter.Mode, event, body string, comments ...map[string]any) (*ghcore.Response, markers.Marker, error) {
	t.Helper()
	entry := &core.AuditEntry{RunID: e.run.ID, At: e.clock.Now(), Agent: e.run.Agent, Subject: key,
		Action: "pr.review", Method: http.MethodPost, Path: reviewsPath(ghclient.RefOf(key)), Outcome: core.AuditPending}
	if event == "APPROVE" {
		entry.Action = "pr.approve"
	}
	if err := e.host.AppendAudit(ctx, entry); err != nil {
		t.Fatal(err)
	}
	m := markers.Marker{Agent: e.run.Agent, Run: e.run.ID, Call: entry.Seq, SHA: sha}
	entry.Marker = m.String()
	if err := e.host.SettleAudit(ctx, entry); err != nil {
		t.Fatal(err)
	}
	cs := []any{}
	for _, c := range comments {
		c["body"] = markers.WithMarker(c["body"].(string), m)
		cs = append(cs, c)
	}
	b := map[string]any{"body": markers.WithMarker(body, m), "comments": cs, "commit_id": sha}
	if event != "" {
		b["event"] = event
	}
	req := &ghapi.Request{Action: entry.Action, Method: http.MethodPost, Path: reviewsPath(ghclient.RefOf(key)), Repo: repo, Number: 7, Body: b}
	resp, err := e.d.Deliver(ctx, ghapi.Delivery{Run: e.run, Mode: mode, Request: req, Marker: m})
	return resp, m, err
}

func (e *env) drafts(t *testing.T) []*Draft {
	t.Helper()
	all, err := e.d.drafts(ctx, DraftSending, DraftWaiting, DraftPending, DraftPosted,
		DraftRejected, DraftFailed, DraftDiscarded, DraftSuperseded)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func (e *env) draft(t *testing.T, id int64) *Draft {
	t.Helper()
	r, err := e.host.GetRecord(ctx, DraftsCollection, strconv.FormatInt(id, 10))
	if err != nil {
		t.Fatal(err)
	}
	d, err := draftOf(r)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// feedback is every feedback record, by id.
func (e *env) feedback(t *testing.T) []Feedback {
	t.Helper()
	recs, err := e.host.ListRecords(ctx, adapter.FeedbackCollection)
	if err != nil {
		t.Fatal(err)
	}
	var out []Feedback
	for _, r := range recs {
		var f Feedback
		if err := json.Unmarshal(r.Value, &f); err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

func (e *env) tick(t *testing.T) {
	t.Helper()
	if err := e.d.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}
}

func (e *env) audit(t *testing.T, seq int) *core.AuditEntry {
	t.Helper()
	entries, err := e.host.RunAudit(ctx, e.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range entries {
		if a.Seq == seq {
			return a
		}
	}
	t.Fatalf("no audit entry %d", seq)
	return nil
}
