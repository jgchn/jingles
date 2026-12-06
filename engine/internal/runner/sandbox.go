package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
)

// sandbox-run [--timeout SECONDS] [--] CMD [ARGS...]: runs a command on a copy of
// the worktree in a sandbox pod. It POSTs a SandboxRequest (cwd relative to the
// worktree) to $JINGLES_SANDBOX_URL/v1/exec with the run token from the token
// file, prints the output, and exits with the command's exit code. Without a
// readable token file it exits 2; on transport or HTTP errors, 125.

const (
	SandboxErrorExit   = 125
	SandboxNoTokenExit = 2
	// Requests may queue behind other sandboxes, so wait well past the test timeout.
	sandboxHTTPTimeout = time.Hour
)

// SandboxRequest is the body of POST /v1/exec. TimeoutS is null when unset; the
// controller caps it at limits.test_timeout.
type SandboxRequest struct {
	Argv     []string `json:"argv"`
	Cwd      string   `json:"cwd"`
	TimeoutS *int     `json:"timeout_s"`
}

// SandboxResponse is the 200 answer; ExitCode is 124 on timeout.
type SandboxResponse struct {
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	TimedOut bool   `json:"timed_out"`
}

// ParseSandboxArgs parses sandbox-run's arguments: an optional --timeout before
// the command, and an optional -- that ends the options.
func ParseSandboxArgs(args []string) (cmd []string, timeout *int, err error) {
	for len(args) > 0 {
		if args[0] == "--" {
			args = args[1:]
			break
		}
		v, inline := strings.CutPrefix(args[0], "--timeout=")
		if !inline && args[0] != "--timeout" {
			break
		}
		if !inline {
			if len(args) < 2 {
				return nil, nil, errors.New("--timeout needs SECONDS")
			}
			v, args = args[1], args[1:]
		}
		args = args[1:]
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, nil, fmt.Errorf("--timeout %q: want whole seconds", v)
		}
		timeout = &n
	}
	if len(args) == 0 {
		return nil, nil, errors.New("missing command")
	}
	return args, timeout, nil
}

// RequestExec sends one request to the sandbox API.
func RequestExec(ctx context.Context, baseURL, token string, req SandboxRequest, timeout time.Duration) (SandboxResponse, error) {
	var out SandboxResponse
	body, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/v1/exec", bytes.NewReader(body))
	if err != nil {
		return out, fmt.Errorf("sandbox API request failed: %w", err)
	}
	hreq.Header.Set(core.RunTokenHeader, "Bearer "+token)
	hreq.Header.Set("Content-Type", "application/json")
	client := &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext},
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return out, fmt.Errorf("sandbox API request failed: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return out, fmt.Errorf("sandbox API request failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return out, fmt.Errorf("sandbox API returned %d: %s", resp.StatusCode, b)
	}
	var raw struct {
		ExitCode *int    `json:"exit_code"`
		Output   *string `json:"output"`
		TimedOut bool    `json:"timed_out"`
	}
	if err := json.Unmarshal(b, &raw); err != nil || raw.ExitCode == nil || raw.Output == nil {
		return out, fmt.Errorf("sandbox API request failed: unexpected answer %q", b)
	}
	return SandboxResponse{ExitCode: *raw.ExitCode, Output: *raw.Output, TimedOut: raw.TimedOut}, nil
}

// relativeCwd is the working directory relative to the worktree, which it must be in.
func relativeCwd(worktree string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if cwd, err = filepath.EvalSymlinks(cwd); err != nil {
		return "", err
	}
	wt, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(wt, cwd)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("run sandbox-run from inside the worktree %s", worktree)
	}
	return rel, nil
}

// SandboxMain is sandbox-run; it returns the exit code.
func SandboxMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cmd, timeout, err := ParseSandboxArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "usage: sandbox-run [--timeout SECONDS] [--] CMD [ARGS...]\nsandbox-run: %v\n", err)
		return podkit.ExitUsage
	}
	token, err := podkit.ReadToken(os.Getenv(core.EnvTokenFile))
	if err != nil {
		fmt.Fprintf(stderr, "sandbox-run: $%s is unset or unreadable\n", core.EnvTokenFile)
		return SandboxNoTokenExit
	}
	vals, err := podkit.RequireEnv(core.EnvWorktree, core.EnvSandboxURL)
	if err != nil {
		fmt.Fprintf(stderr, "sandbox-run: %v\n", err)
		return SandboxErrorExit
	}
	cwd, err := relativeCwd(vals[0])
	if err != nil {
		fmt.Fprintf(stderr, "sandbox-run: %v\n", err)
		return SandboxErrorExit
	}
	httpTimeout := sandboxHTTPTimeout
	if timeout != nil {
		httpTimeout += time.Duration(*timeout) * time.Second
	}
	resp, err := RequestExec(ctx, vals[1], token, SandboxRequest{Argv: cmd, Cwd: cwd, TimeoutS: timeout}, httpTimeout)
	if err != nil {
		fmt.Fprintf(stderr, "sandbox-run: %v\n", err)
		return SandboxErrorExit
	}
	io.WriteString(stdout, resp.Output)
	if resp.TimedOut {
		fmt.Fprintln(stderr, "sandbox-run: command timed out")
	}
	return resp.ExitCode
}
