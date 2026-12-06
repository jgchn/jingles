package all

import (
	"path/filepath"
	"slices"
	"testing"
)

// TestInfosListEveryAdapter keeps infos.go current: an adapter added to or
// removed from adapters/ needs go generate.
func TestInfosListEveryAdapter(t *testing.T) {
	mains, err := filepath.Glob(filepath.Join("..", "..", "adapters", "*", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, m := range mains {
		want = append(want, filepath.Base(filepath.Dir(m)))
	}
	for _, info := range Infos {
		got = append(got, info.Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("Infos are %q, adapters/ has %q: run go generate ./all in integration/", got, want)
	}
}
