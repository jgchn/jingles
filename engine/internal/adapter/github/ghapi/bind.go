package ghapi

import (
	"context"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
)

// bindMode is how far an action may reach from the run's subject.
type bindMode int

const (
	bindSubject bindMode = iota // the default: the run's PR or issue
	bindRepo                    // a grant entry with target: repo, anywhere in the run's repo
	bindRead                    // reads: the run's repo, and the subject wherever a number is named
)

// bind checks that req acts on the run's subject: the number in its path, its
// nodes' parents, or for a path with an id and no number, what that id names.
// No mode reaches another repo.
func (p *API) bind(ctx context.Context, c *call, req *Request, mode bindMode) *refusal {
	subj := c.run.Subject
	if req.Repo == "" {
		return deny("cannot tell which repo %s acts on; declare its node ids", req.Action)
	}
	if !c.own {
		return bindElsewhere(c, req, mode)
	}
	if !strings.EqualFold(req.Repo, ghclient.RefOf(subj).Repo) {
		return deny("%s acts on a repo that is not this run's repo, %s", req.Action, ghclient.RefOf(subj).Repo)
	}
	for _, v := range sortedKeys(req.Nodes) {
		if n := req.Nodes[v]; !strings.EqualFold(n.Subject.Repo, ghclient.RefOf(subj).Repo) {
			return deny("the node in %s belongs to %s, not this run's repo, %s", v, n.Subject.Repo, ghclient.RefOf(subj).Repo)
		}
	}
	if mode == bindRepo {
		return nil
	}
	var nums []int
	if req.Number != 0 {
		nums = append(nums, req.Number)
	}
	for _, v := range sortedKeys(req.Nodes) {
		nums = append(nums, req.Nodes[v].Subject.Number)
	}
	if len(nums) == 0 && mode == bindSubject {
		n, ref := p.resolveID(ctx, c, req)
		if ref != nil {
			return ref
		}
		nums = append(nums, n)
	}
	for _, n := range nums {
		if n == 0 {
			return deny("%s acts on the repo, not this run's subject; only a grant with target: repo may", req.Action)
		}
		if n != ghclient.RefOf(subj).Number {
			return deny("%s acts on %s#%d, not this run's subject, %s", req.Action, ghclient.RefOf(subj).Repo, n, subj)
		}
	}
	return nil
}

// idRoutes are REST objects named by id alone, and how to tell which subject one
// belongs to: a URL field ending in its PR or issue number, or, for CI objects,
// their commit, which must be the run's head or the subject's current one.
var idRoutes = []struct{ prefix, urlField string }{
	{"/repos/{repo}/pulls/comments/{id}", "pull_request_url"},
	{"/repos/{repo}/issues/comments/{id}", "issue_url"},
	{"/repos/{repo}/actions/runs/{id}", ""},
	{"/repos/{repo}/actions/jobs/{id}", ""},
	{"/repos/{repo}/check-runs/{id}", ""},
}

// resolveID reads the object a path's {id} names, to bind it to a subject.
func (p *API) resolveID(ctx context.Context, c *call, req *Request) (int, *refusal) {
	id, _ := req.Params["id"].(int64)
	for _, r := range idRoutes {
		if id == 0 || (req.Route != r.prefix && !strings.HasPrefix(req.Route, r.prefix+"/")) {
			continue
		}
		path := strings.NewReplacer("{repo}", req.Repo, "{id}", strconv.FormatInt(id, 10)).Replace(r.prefix)
		v, err := p.getJSON(ctx, path)
		if err != nil {
			return 0, deny("cannot read %s to tell which subject it belongs to: %v", path, err)
		}
		obj, _ := v.(map[string]any)
		if r.urlField != "" {
			u, _ := obj[r.urlField].(string)
			n, err := strconv.Atoi(u[strings.LastIndexByte(u, '/')+1:])
			if err != nil || n <= 0 {
				return 0, deny("%s names no PR or issue", path)
			}
			return n, nil
		}
		head, _ := obj["head_sha"].(string)
		if head != "" && (head == c.run.Version || head == c.snap.Version()) {
			return ghclient.RefOf(c.run.Subject).Number, nil
		}
		return 0, deny("%s is on commit %q, not this run's head", path, head)
	}
	return 0, deny("cannot tell which PR or issue %s acts on; only a grant with target: repo may act without one", req.Action)
}

// onSubject reports whether an audited REST path names the subject's number, so
// a marker that is not found there means the call did not land. GraphQL calls
// bind through their nodes, which the proxy checked against the subject.
func onSubject(path string, number int) bool {
	route, _, _ := strings.Cut(path, "?")
	if !strings.HasPrefix(route, "/github/repos/") && !strings.HasPrefix(route, "/repos/") {
		return true
	}
	segs := strings.Split(route, "/")
	want := strconv.Itoa(number)
	for i := 0; i+1 < len(segs); i++ {
		if (segs[i] == "issues" || segs[i] == "pulls") && segs[i+1] == want {
			return true
		}
	}
	return false
}

// bindElsewhere binds a call whose run's subject is on another connection: there
// is no subject here, so only an entry with target: repo reaches anything, and
// only the connection's repos.
func bindElsewhere(c *call, req *Request, mode bindMode) *refusal {
	if mode != bindRepo {
		return deny("%s is off the subject's connection (%s), so its grant entry must name a target", req.Action, c.run.Subject.Origin)
	}
	if !c.inRepos(req.Repo) {
		return deny("%s acts on %s, which is not one of %s's repos", req.Action, req.Repo, c.conn)
	}
	for _, v := range sortedKeys(req.Nodes) {
		if n := req.Nodes[v]; !c.inRepos(n.Subject.Repo) {
			return deny("the node in %s belongs to %s, which is not one of %s's repos", v, n.Subject.Repo, c.conn)
		}
	}
	return nil
}
