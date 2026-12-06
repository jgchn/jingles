package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
)

// jingles-llm-proxy is the agent pod's LiteLLM sidecar. It keeps the LiteLLM key
// out of the agent's container: claude talks to it on LLMProxyAddr with a
// placeholder token, and it alone has LITELLM_KEY. It forwards POST /v1/messages
// and /v1/messages/count_tokens to the upstream with its own Authorization
// header, drops client credentials, caps request bodies at LLMMaxBody, streams
// responses (SSE included) as they arrive, and answers 404 to everything else.

const (
	LLMProxyAddr = "127.0.0.1:4000"
	LLMMaxBody   = 20 << 20
)

var llmPaths = []string{"/v1/messages", "/v1/messages/count_tokens"}

// Never forwarded: hop-by-hop headers, client credentials, and ones the client sets.
var (
	hopByHop    = []string{"Connection", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}
	dropRequest = append(slices.Clone(hopByHop),
		"Authorization", "X-Api-Key", "Proxy-Authorization", "Cookie", "Host", "Content-Length", "Accept-Encoding")
)

// LLMProxy forwards the Messages endpoints to Upstream with Key.
type LLMProxy struct {
	Upstream string // LiteLLM's base URL
	Key      string
	Client   *http.Client
}

// NewLLMProxy returns a proxy with a client fit for long generations: a stream
// may run for minutes, so only connecting and the first response byte are timed.
func NewLLMProxy(upstream, key string) *LLMProxy {
	return &LLMProxy{
		Upstream: strings.TrimRight(upstream, "/"),
		Key:      key,
		Client: &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			ResponseHeaderTimeout: 10 * time.Minute,
		}},
	}
}

func (p *LLMProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.RawPath != "" || !slices.Contains(llmPaths, r.URL.Path) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if len(r.TransferEncoding) > 0 || r.ContentLength < 0 {
		http.Error(w, "content-length required; chunked request bodies are not accepted", http.StatusLengthRequired)
		return
	}
	if r.ContentLength > LLMMaxBody {
		http.Error(w, fmt.Sprintf("request body over %d bytes", LLMMaxBody), http.StatusRequestEntityTooLarge)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, r.ContentLength))
	if err != nil {
		http.Error(w, "reading the request body", http.StatusBadRequest)
		return
	}
	target := p.Upstream + r.URL.Path
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	up, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "bad upstream URL", http.StatusBadGateway)
		return
	}
	for k, vs := range r.Header {
		if !slices.Contains(dropRequest, http.CanonicalHeaderKey(k)) {
			up.Header[k] = vs
		}
	}
	up.Header.Set("Authorization", "Bearer "+p.Key)
	// identity, so SSE chunks pass straight on (and Go does not decompress them).
	up.Header.Set("Accept-Encoding", "identity")
	resp, err := p.Client.Do(up)
	if err != nil {
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		if !slices.Contains(hopByHop, http.CanonicalHeaderKey(k)) {
			w.Header()[k] = vs
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // the client went away
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return // done, or upstream went away mid-stream; the connection closes
		}
	}
}

// LLMProxyCheck is jingles-llm-proxy --check, the sidecar's exec probe: it
// listens on loopback only, so a kubelet TCP probe of the pod IP cannot reach it.
func LLMProxyCheck(stderr io.Writer) int {
	conn, err := net.DialTimeout("tcp", LLMProxyAddr, 2*time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "jingles-llm-proxy: %v\n", err)
		return 1
	}
	conn.Close()
	return 0
}

// LLMProxyMain is jingles-llm-proxy. It exits 0 on SIGTERM (ctx canceled): as
// PID 1 in its container it would otherwise wait out the grace period and be killed.
func LLMProxyMain(ctx context.Context, stderr io.Writer) int {
	key, upstream := os.Getenv(core.EnvLiteLLMKey), os.Getenv(core.EnvLLMUpstream)
	if key == "" || upstream == "" {
		fmt.Fprintf(stderr, "jingles-llm-proxy: %s and %s are required\n", core.EnvLiteLLMKey, core.EnvLLMUpstream)
		return 1
	}
	srv := &http.Server{Addr: LLMProxyAddr, Handler: NewLLMProxy(upstream, key), ReadHeaderTimeout: 30 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		fmt.Fprintf(stderr, "jingles-llm-proxy: %v\n", err)
		return 1
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			fmt.Fprintf(stderr, "jingles-llm-proxy: %v\n", err)
		}
		return 0
	}
}
