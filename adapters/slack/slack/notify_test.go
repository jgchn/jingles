package slack

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// secretPath is the webhook URL's secret part, which must never leave the adapter.
const secretPath = "/services/T0/B0/s3cretpath"

// Notify, the alert path, retries 429 and 5xx (honoring Retry-After), gives up on
// other 4xx at once, and never names the webhook URL in its errors.
func TestNotifyRetriesAndNeverShowsTheURL(t *testing.T) {
	var got []string
	status := []int{503, 429, 200}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body["message"])
		code := 404
		if len(status) > 0 {
			code, status = status[0], status[1:]
		}
		if code == 429 {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(code)
		io.WriteString(w, "no_service at "+r.URL.Path)
	}))
	defer srv.Close()
	var slept []time.Duration
	c := &Conn{
		name: "slack-alerts", webhooks: map[string]string{"alerts": srv.URL + secretPath}, http: srv.Client(),
		Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil },
	}
	ctx := context.Background()
	if err := c.Notify(ctx, "alerts", "Ready to merge"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "Ready to merge" || len(slept) != 2 || slept[0] != backoff || slept[1] != 7*time.Second {
		t.Errorf("messages %q, slept %v", got, slept)
	}

	leaks := func(err error) bool {
		return err == nil || strings.Contains(err.Error(), "s3cretpath") || strings.Contains(err.Error(), srv.URL)
	}
	got = nil
	if err := c.Notify(ctx, "alerts", "hi"); leaks(err) || len(got) != 1 {
		t.Errorf("a 404 is not retried and hides the URL: %v after %d tries", err, len(got))
	}
	srv.Close() // net/http's transport error names the URL
	if err := c.Notify(ctx, "alerts", "hi"); leaks(err) {
		t.Errorf("transport error: %v", err)
	}
}
