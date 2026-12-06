// Package podkit is what every tool in a run's pod shares: the api-proxy client,
// the run token, and the exit codes. It holds no credential beyond the run token
// and names no adapter; a tool sets the headers its adapter wants.
package podkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
)

// Exit codes the tools share, so an agent can tell a refusal from a failure.
const (
	ExitFailed  = 1 // an HTTP error or a git failure
	ExitUsage   = 2 // arguments or environment the tool does not accept
	ExitRefused = 3 // api-proxy refused the call (core.Refusal)
)

// Timeout covers the slowest call, a push, which fetches into the mirror and pushes.
const Timeout = 10 * time.Minute

// ProxyClient calls api-proxy with the run token. The token comes only from the
// file agent-run wrote, never from the environment.
type ProxyClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// Header is sent with every request, under the run token and Content-Type.
	Header http.Header
}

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
	return &ProxyClient{BaseURL: strings.TrimRight(base, "/"), Token: tok, HTTP: &http.Client{Timeout: Timeout}}, nil
}

// ProxyResponse is api-proxy's answer: the upstream's own for a forwarded call.
type ProxyResponse struct {
	Status int
	Body   []byte
}

// Refusal is the proxy's refusal, or nil when the answer is not one. An
// upstream's own 403s (rate limits, say) have no "refused" field, so they are
// not refusals.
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
	for k, vs := range c.Header {
		req.Header[k] = append([]string(nil), vs...)
	}
	req.Header.Set(core.RunTokenHeader, "Bearer "+c.Token)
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

// Report prints a proxy answer the way every tool does and returns the exit
// code: the body on stdout; a refusal's reason, or the HTTP status, on stderr.
func Report(prog string, resp *ProxyResponse, stdout, stderr io.Writer) int {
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

// ReadToken reads a run token file; an empty file is an error, so a tool never
// sends an empty bearer token.
func ReadToken(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("$%s is not set", core.EnvTokenFile)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("the run token file is empty")
	}
	return tok, nil
}

// RequireEnv returns the named variables, or an error naming the first unset one.
func RequireEnv(names ...string) ([]string, error) {
	out := make([]string, len(names))
	for i, n := range names {
		if out[i] = os.Getenv(n); out[i] == "" {
			return nil, fmt.Errorf("$%s is not set", n)
		}
	}
	return out, nil
}
