package runner

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
)

const llmKey = "real-litellm-key"

// llmUpstream is a fake LiteLLM that records requests and answers with respond.
type llmUpstream struct {
	mu      sync.Mutex
	reqs    []*http.Request
	bodies  [][]byte
	respond http.HandlerFunc
}

func newLLMProxyTest(t *testing.T) (*llmUpstream, string) {
	t.Helper()
	up := &llmUpstream{respond: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok": true}`)
	}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		up.reqs, up.bodies = append(up.reqs, r), append(up.bodies, b)
		respond := up.respond
		up.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(upstream.Close)
	proxy := httptest.NewServer(NewLLMProxy(upstream.URL+"/", llmKey))
	t.Cleanup(proxy.Close)
	return up, proxy.URL
}

func (u *llmUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.reqs)
}

func TestLLMProxyForwardsTheMessagesPathsWithItsOwnKey(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		up, proxy := newLLMProxyTest(t)
		req, _ := http.NewRequest("POST", proxy+path+"?beta=true", strings.NewReader(`{"m":1}`))
		req.Header.Set("Authorization", "Bearer jingles-sidecar")
		req.Header.Set("X-Api-Key", "client-key")
		req.Header.Set("Cookie", "c=1")
		req.Header.Set("Anthropic-Version", "2023-06-01")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != `{"ok": true}` || resp.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
		got := up.reqs[0]
		if got.URL.RequestURI() != path+"?beta=true" || string(up.bodies[0]) != `{"m":1}` {
			t.Errorf("forwarded %s %q", got.URL.RequestURI(), up.bodies[0])
		}
		if a := got.Header.Values("Authorization"); len(a) != 1 || a[0] != "Bearer "+llmKey {
			t.Errorf("authorization = %v", a)
		}
		if got.Header.Get("X-Api-Key") != "" || got.Header.Get("Cookie") != "" || got.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("headers = %v", got.Header)
		}
		if got.Header.Get("Anthropic-Version") != "2023-06-01" {
			t.Error("dropped anthropic-version")
		}
	}
}

func TestLLMProxyRefusesEverythingElse(t *testing.T) {
	up, proxy := newLLMProxyTest(t)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/messages"},
		{"POST", "/v1/models"},
		{"POST", "/v1/messages/batches"},
		{"POST", "/v1/chat/completions"},
		{"POST", "/v1/messages/../models"},
		{"POST", "//evil.example/v1/messages"},
		{"POST", "/v1/messages%2F"},
		{"POST", "/"},
		{"DELETE", "/v1/messages"},
		{"PUT", "/v1/messages"},
	} {
		// A raw request, so no client cleans the path first.
		conn, err := net.Dial("tcp", strings.TrimPrefix(proxy, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(conn, tc.method+" "+tc.path+" HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil || resp.StatusCode != 404 {
			t.Errorf("%s %s: %v %v", tc.method, tc.path, resp, err)
		}
		conn.Close()
	}
	if up.count() != 0 {
		t.Errorf("forwarded %d requests", up.count())
	}
}

func TestLLMProxyRefusesOversizeAndUnsizedBodies(t *testing.T) {
	up, proxy := newLLMProxyTest(t)
	big := bytes.Repeat([]byte("x"), LLMMaxBody+1)
	resp, err := http.Post(proxy+"/v1/messages", "application/json", bytes.NewReader(big))
	if err != nil || resp.StatusCode != 413 {
		t.Errorf("oversize: %v %v", resp, err)
	}
	// An io.Reader of unknown length goes chunked, with no content-length.
	resp, err = http.Post(proxy+"/v1/messages", "application/json", io.MultiReader(strings.NewReader("{}")))
	if err != nil || resp.StatusCode != 411 {
		t.Errorf("chunked: %v %v", resp, err)
	}
	if up.count() != 0 {
		t.Errorf("forwarded %d requests", up.count())
	}
}

func TestLLMProxyStreamsSSEAsItArrives(t *testing.T) {
	up, proxy := newLLMProxyTest(t)
	firstRead := make(chan struct{})
	// The second event is only sent once the client has read the first, so a
	// buffering proxy would never deliver the first on its own.
	up.respond = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-firstRead:
		case <-time.After(5 * time.Second):
		}
		io.WriteString(w, "event: message_stop\ndata: {}\n\n")
	}
	resp, err := http.Post(proxy+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("content-type = %s", resp.Header.Get("Content-Type"))
	}
	rd := bufio.NewReader(resp.Body)
	done := make(chan string)
	go func() {
		var first string
		for range 3 {
			line, _ := rd.ReadString('\n')
			first += line
		}
		done <- first
	}()
	select {
	case first := <-done:
		if first != "event: message_start\ndata: {}\n\n" {
			t.Errorf("first event = %q", first)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the first event was buffered")
	}
	close(firstRead)
	rest, _ := io.ReadAll(rd)
	if string(rest) != "event: message_stop\ndata: {}\n\n" {
		t.Errorf("rest = %q", rest)
	}
}

func TestLLMProxyUpstreamFailureIsA502(t *testing.T) {
	proxy := httptest.NewServer(NewLLMProxy("http://127.0.0.1:1", llmKey))
	defer proxy.Close()
	resp, err := http.Post(proxy.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil || resp.StatusCode != 502 {
		t.Errorf("%v %v", resp, err)
	}
}

func TestLLMProxyMainRequiresTheKeyAndUpstream(t *testing.T) {
	t.Setenv(core.EnvLiteLLMKey, "")
	t.Setenv(core.EnvLLMUpstream, "https://litellm.test")
	var stderr bytes.Buffer
	if code := LLMProxyMain(context.Background(), &stderr); code != 1 || !strings.Contains(stderr.String(), "LITELLM_KEY") {
		t.Errorf("%d %s", code, stderr.String())
	}
}

func TestLLMProxyMainExitsCleanlyWhenStopped(t *testing.T) {
	t.Setenv(core.EnvLiteLLMKey, llmKey)
	t.Setenv(core.EnvLLMUpstream, "https://litellm.test")
	ctx, cancel := context.WithCancel(context.Background())
	var stderr bytes.Buffer
	done := make(chan int)
	go func() { done <- LLMProxyMain(ctx, &stderr) }()
	// The probe passes once it listens.
	checked := false
	for range 50 {
		if LLMProxyCheck(io.Discard) == 0 {
			checked = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	code := <-done
	if strings.Contains(stderr.String(), "address already in use") {
		t.Skip("port 4000 is taken on this machine")
	}
	if code != 0 || !checked {
		t.Errorf("exit %d, probe passed %v: %s", code, checked, stderr.String())
	}
}
