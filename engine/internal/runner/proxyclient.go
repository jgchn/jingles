package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// ProxyClient calls api-proxy with the run token. The token comes only from the
// file agent-run wrote, never from the environment.
type ProxyClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// proxyTimeout covers the built-in push, which fetches into the mirror and pushes.
const proxyTimeout = 10 * time.Minute

// NewProxyClientFromEnv reads $JINGLES_PROXY_URL and the run token file.
func NewProxyClientFromEnv() (*ProxyClient, error) {
	base := os.Getenv(core.EnvProxyURL)
	if base == "" {
		return nil, fmt.Errorf("$%s is not set", core.EnvProxyURL)
	}
	tok, err := ReadToken(os.Getenv(core.EnvTokenFile))
	if err != nil {
		return nil, fmt.Errorf("no run token ($%s): %w", core.EnvTokenFile, err)
	}
	return &ProxyClient{BaseURL: strings.TrimRight(base, "/"), Token: tok, HTTP: &http.Client{Timeout: proxyTimeout}}, nil
}

// ProxyResponse is api-proxy's answer: GitHub's own for a forwarded call.
type ProxyResponse struct {
	Status int
	Body   []byte
}

// Refusal is the proxy's refusal, or nil when the answer is not one. GitHub's own
// 403s (rate limits, say) have no "refused" field, so they are not refusals.
func (r *ProxyResponse) Refusal() *core.Refusal {
	if r.Status != http.StatusForbidden && r.Status != http.StatusConflict {
		return nil
	}
	var ref core.Refusal
	if json.Unmarshal(r.Body, &ref) != nil || ref.Refused == "" {
		return nil
	}
	return &ref
}

// OK reports a 2xx status.
func (r *ProxyResponse) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Do sends one request to path under the proxy's base URL.
func (c *ProxyClient) Do(ctx context.Context, method, path string, body []byte) (*ProxyResponse, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set(core.RunTokenHeader, "Bearer "+c.Token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &ProxyResponse{Status: resp.StatusCode, Body: b}, nil
}

// report prints a proxy answer the way every helper does and returns the exit
// code: the body on stdout; a refusal's reason, or the HTTP status, on stderr.
func report(prog string, resp *ProxyResponse, stdout, stderr io.Writer) int {
	if ref := resp.Refusal(); ref != nil {
		fmt.Fprintf(stderr, "%s: refused: %s\n", prog, ref.Refused)
		return ExitRefused
	}
	stdout.Write(resp.Body)
	if len(resp.Body) > 0 && resp.Body[len(resp.Body)-1] != '\n' {
		fmt.Fprintln(stdout)
	}
	if !resp.OK() {
		fmt.Fprintf(stderr, "%s: HTTP %d\n", prog, resp.Status)
		return ExitFailed
	}
	return 0
}
