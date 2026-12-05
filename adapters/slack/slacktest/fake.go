// Package slacktest is a fake Slack, the Slack adapter's mock connection: it
// takes webhook posts at any path, records them, and answers 200 unless told
// to fail. The adapter reaches it through slack.EnvURL, which puts the fake's
// URL in place of https://hooks.slack.com/ and keeps the webhook's path. The
// adapter's conformance test and the end-to-end job's fakeslack server
// (cmd/fakeslack) share it.
package slacktest

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// Fake is the fake Slack; it is an http.Handler.
type Fake struct {
	mu    sync.Mutex
	posts []Post
	fail  []int
}

// Post is one webhook post: the webhook's path (its URL after
// https://hooks.slack.com/) and its JSON body.
type Post struct {
	Webhook string          `json:"webhook"`
	Body    json.RawMessage `json:"body"`
}

// Text is the post's text, or its message (Notify's), "" when it has neither.
func (p Post) Text() string {
	var m map[string]any
	_ = json.Unmarshal(p.Body, &m)
	for _, k := range []string{"text", "message"} {
		if s, ok := m[k].(string); ok {
			return s
		}
	}
	return ""
}

// Fail has the next posts answered with these statuses, in order; after them
// posts succeed again.
func (f *Fake) Fail(status ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = append(f.fail, status...)
}

// Posts are the posts the fake took, oldest first, failed ones too.
func (f *Fake) Posts() []Post {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posts)
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "invalid_method", http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(r.Body)
	if !json.Valid(body) {
		http.Error(w, "invalid_payload", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.posts = append(f.posts, Post{Webhook: strings.TrimPrefix(r.URL.Path, "/"), Body: body})
	status := http.StatusOK
	if len(f.fail) > 0 {
		status, f.fail = f.fail[0], f.fail[1:]
	}
	f.mu.Unlock()
	if status != http.StatusOK {
		http.Error(w, "fake_failure", status)
		return
	}
	io.WriteString(w, "ok")
}
