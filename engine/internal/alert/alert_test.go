package alert

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/store"
)

var ctx = context.Background()

func testConfig(t *testing.T, alerts string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`
owner: jgchn
connections:
  slack-alerts:
    adapter: slack
    secrets: { alerts: jingles-slack-alerts }
llm: { base_url: http://litellm }
images: { agent: a, sandbox: s }
alerts: ` + alerts + `
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// notifier records what it is sent.
type notifier struct{ got []string }

func (n *notifier) Notify(_ context.Context, to, text string) error {
	n.got = append(n.got, to+" "+text)
	return nil
}

// An alert goes to the alerts connection's Notifier, to the webhook alerts:
// names. Slack's own tests check what it posts.
func TestPingsGoThroughTheSlackConnection(t *testing.T) {
	cfg := testConfig(t, "{ connection: slack-alerts, webhook: alerts }")
	n := &notifier{}
	s := &Sink{Config: func() *config.Config { return cfg }, Notifier: func(_ context.Context, conn string) (adapter.Notifier, error) {
		if conn != "slack-alerts" {
			t.Errorf("notified through %s", conn)
		}
		return n, nil
	}}
	if err := s.Send(ctx, core.Alert{Kind: "ready", Text: "Ready to merge", URL: "https://github.com/o/r/pull/1"}); err != nil {
		t.Fatal(err)
	}
	if want := "alerts Ready to merge https://github.com/o/r/pull/1"; len(n.got) != 1 || n.got[0] != want {
		t.Errorf("notified %q, want %q", n.got, want)
	}
}

func TestFormatKeepsTheURL(t *testing.T) {
	url := "https://github.com/o/r/pull/1"
	if got := Format(core.Alert{Text: "Ready", URL: url}); got != "Ready "+url {
		t.Errorf("Format = %q", got)
	}
	if got := Format(core.Alert{Text: "See " + url, URL: url}); got != "See "+url {
		t.Errorf("a URL in the text is not repeated: %q", got)
	}
	long := adapter.FitMessage(Format(core.Alert{Text: strings.Repeat("x", 7000), URL: url}), 3500)
	if !strings.HasSuffix(long, "... "+url) || len(long) > 3500 {
		t.Errorf("a long detail cut the URL off: ...%q", long[len(long)-60:])
	}
}

func TestNoConnectionOnlyLogs(t *testing.T) {
	cfg := testConfig(t, "{}")
	s := &Sink{Config: func() *config.Config { return cfg }}
	if err := s.Send(ctx, core.Alert{Kind: "x", Text: "y"}); err != nil {
		t.Error(err)
	}
}

type recordSink struct {
	sent []core.Alert
	err  error
}

func (r *recordSink) Send(_ context.Context, a core.Alert) error {
	if r.err != nil {
		return r.err
	}
	r.sent = append(r.sent, a)
	return nil
}

func TestLimitedSendsOneOfAKindPerHour(t *testing.T) {
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := core.NewFakeClock(time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC))
	sink := &recordSink{err: io.ErrUnexpectedEOF}
	l := &Limited{Sink: sink, Store: st, Clock: clock}
	// A failed send does not stamp the kind.
	if err := l.Send(ctx, core.Alert{Kind: "github"}); err == nil {
		t.Fatal("sink error swallowed")
	}
	sink.err = nil
	l.Send(ctx, core.Alert{Kind: "github", Text: "1"})
	l.Send(ctx, core.Alert{Kind: "github", Text: "2"})
	l.Send(ctx, core.Alert{Kind: "run_failed", Text: "3"})
	clock.Advance(RateLimit)
	l.Send(ctx, core.Alert{Kind: "github", Text: "4"})
	var texts []string
	for _, a := range sink.sent {
		texts = append(texts, a.Text)
	}
	if strings.Join(texts, ",") != "1,3,4" {
		t.Errorf("sent = %v", texts)
	}
}
