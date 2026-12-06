package adapter_test

import (
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
)

// A long message is cut to the limit, keeping a link that ends it.
func TestFitMessage(t *testing.T) {
	url := "https://github.com/o/r/pull/1"
	if got := adapter.FitMessage("short "+url, 100); got != "short "+url {
		t.Errorf("a short message changed: %q", got)
	}
	got := adapter.FitMessage(strings.Repeat("x", 200)+" "+url, 100)
	if len(got) > 100 || !strings.HasSuffix(got, "... "+url) {
		t.Errorf("long with a link = %q", got)
	}
	got = adapter.FitMessage(strings.Repeat("é", 100), 51)
	if len(got) > 51 || !strings.HasSuffix(got, "...") || !strings.HasPrefix(got, "éé") || strings.ContainsRune(got, '�') {
		t.Errorf("long without a link = %q", got)
	}
}
