// Package ghcore is what every part of the GitHub adapter shares, its run-pod
// tools included: the subject kinds, the push a run asks for, and the transport
// every GitHub call goes through. It imports only adapterkit/core, so a tool
// that needs it stays small.
package ghcore

import (
	"context"
	"net/http"

	"github.com/jgchn/jingles/adapterkit/core"
)

// The kinds a GitHub connection's subjects are.
const (
	KindPR    core.SubjectKind = "pr"
	KindIssue core.SubjectKind = "issue"
)

// PushPath, under the run's own connection, asks the adapter to push the run's
// bundle (PushRequest).
const PushPath = "/push"

// BundleFile is the bundle in the run dir that jingles-push writes before it
// calls PushPath.
const BundleFile = "push.bundle"

// PushRequest asks for pr.push (fast-forward of the PR head) or, with Create, the
// create-ref variant. The bundle is BundleFile in the run dir; the adapter reads it
// from the PVC and never trusts the pod's claim about its contents.
type PushRequest struct {
	Commit string `json:"commit"`           // the full sha the bundle ends at
	Branch string `json:"branch,omitempty"` // create-ref only: the new branch name
	Create bool   `json:"create,omitempty"`
	// Base, create-ref only, is the default branch commit the run built on. The
	// adapter checks it is still on the default branch; without it, the commit
	// must descend from the default branch's tip at push time.
	Base string `json:"base,omitempty"`
}

// PushResult is the answer to a PushRequest that was carried out.
type PushResult struct {
	Pushed string `json:"pushed"` // the commit now at the branch tip
	Branch string `json:"branch"`
}

// Token picks which of Jingles' GitHub tokens a request uses. The caller chooses:
// the GitHub client never decides on its own to use the write token.
type Token string

const (
	TokenWrite  Token = "write"  // jingles-github
	TokenRead   Token = "read"   // jingles-github-read
	TokenPublic Token = "public" // public repos beyond the watched ones; anonymous if unset
)

// RESTRequest is one GitHub REST call. Path is relative to the API root and may
// carry a query string ("/repos/o/r/pulls?state=open").
type RESTRequest struct {
	Token  Token
	Method string
	Path   string
	Body   []byte      // JSON, or nil
	Header http.Header // extra headers, for example If-None-Match
}

// GraphQLRequest is one GitHub GraphQL call.
type GraphQLRequest struct {
	Token     Token
	Query     string
	Variables map[string]any
}

// Response is GitHub's answer as received. For GraphQL, Body is the whole
// {"data": ..., "errors": ...} document.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// GitHub is the transport every GitHub caller goes through. A non-2xx status is
// a Response, not an error; an error means no usable answer arrived.
type GitHub interface {
	REST(ctx context.Context, req RESTRequest) (*Response, error)
	GraphQL(ctx context.Context, req GraphQLRequest) (*Response, error)
}
