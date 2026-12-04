package proxy

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
)

const (
	// LogTail is how much of a redirected read (an Actions log) the agent gets: the
	// end, where the error is, as github.py's LOG_TAIL_BYTES keeps today.
	LogTail = 64 << 10
	// MaxRead caps any other read; a larger answer is refused rather than cut,
	// since cut JSON would mislead.
	MaxRead = 8 << 20
	// maxRedirects bounds the hops a read follows, each to a declared host.
	maxRedirects = 3
)

// acceptHeader passes on an Accept header that asks for one of GitHub's media
// types (a diff, raw contents); anything else gets GitHub's default.
func acceptHeader(c *call) http.Header {
	a := c.accept
	if a == "application/json" || strings.HasPrefix(a, "application/vnd.github") {
		return http.Header{"Accept": {a}}
	}
	return nil
}

// followRedirect follows a read's redirects, only over https to hosts the action
// declares, and without any token: the target is a signed URL.
func (p *Proxy) followRedirect(ctx context.Context, resp *core.Response, hosts []string) (*core.Response, *refusal, error) {
	client := *p.d.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for hop := 0; resp.Status/100 == 3; hop++ {
		loc := resp.Header.Get("Location")
		if loc == "" {
			return resp, nil, nil
		}
		if hop == maxRedirects {
			return nil, deny("more than %d redirects", maxRedirects), nil
		}
		u, err := url.Parse(loc)
		if err != nil || u.Scheme != "https" || !slices.Contains(hosts, u.Hostname()) {
			host := loc
			if err == nil {
				host = u.Scheme + "://" + u.Host
			}
			return nil, deny("a redirect to %s is not allowed for this read", host), nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, nil, err
		}
		hr, err := client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		body, err := tail(hr.Body, LogTail)
		hr.Body.Close()
		if err != nil {
			return nil, nil, err
		}
		resp = &core.Response{Status: hr.StatusCode, Header: hr.Header, Body: body}
	}
	return resp, nil, nil
}

// tail reads r to its end, keeping the last n bytes.
func tail(r io.Reader, n int) ([]byte, error) {
	buf := make([]byte, 0, 2*n)
	chunk := make([]byte, 32<<10)
	for {
		k, err := r.Read(chunk)
		buf = append(buf, chunk[:k]...)
		if len(buf) > n {
			buf = append(buf[:0], buf[len(buf)-n:]...)
		}
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// capBody keeps a log read's tail, and refuses any other read over MaxRead.
func capBody(resp *core.Response, logs bool) *refusal {
	switch {
	case logs && len(resp.Body) > LogTail:
		resp.Body = resp.Body[len(resp.Body)-LogTail:]
	case !logs && len(resp.Body) > MaxRead:
		return deny("the answer is %d bytes, over the %d a read may pass on", len(resp.Body), MaxRead)
	}
	return nil
}
