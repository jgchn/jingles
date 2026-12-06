package ghapi

import (
	"archive/zip"
	"bytes"
	"net/http"
	"strings"
	"testing"
)

const artHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func artifactOf(head string, repoID, headRepoID int64, expired bool) *artifact {
	a := &artifact{Name: "oracle-tier2", Expired: expired}
	a.WorkflowRun.ID, a.WorkflowRun.HeadSHA = 7, head
	a.WorkflowRun.RepositoryID, a.WorkflowRun.HeadRepositoryID = repoID, headRepoID
	return a
}

func TestArtifactCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    *artifact
		want string
	}{
		{"this head", artifactOf(artHead, 1, 1, false), ""},
		{"another head", artifactOf(strings.Repeat("c", 40), 1, 1, false), "not this run's head"},
		{"a fork's run", artifactOf(artHead, 1, 2, false), "fork"},
		{"no repository", artifactOf(artHead, 0, 0, false), "fork"},
		{"expired", artifactOf(artHead, 1, 1, true), "expired"},
	} {
		ref := tc.a.check("42", artHead)
		if (ref == nil) != (tc.want == "") || (ref != nil && !strings.Contains(ref.reason, tc.want)) {
			t.Errorf("%s: %+v, want %q", tc.name, ref, tc.want)
		}
	}
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, text := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(text))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFromZip(t *testing.T) {
	z := zipOf(t, map[string]string{"out/a.json": `{"a":1}`, "out/": "", "b.json": "{}"})
	if data, ref := fromZip(z, "out/a.json"); ref != nil || string(data) != `{"a":1}` {
		t.Errorf("out/a.json: %q, %+v", data, ref)
	}
	for _, tc := range []struct {
		body       []byte
		name, want string
		status     int
	}{
		{z, "a.json", "has no a.json", http.StatusNotFound},
		{z, "out/", "a directory", http.StatusForbidden},
		{[]byte("not a zip"), "a.json", "not a zip", http.StatusBadGateway},
	} {
		if _, ref := fromZip(tc.body, tc.name); ref == nil || ref.status != tc.status || !strings.Contains(ref.reason, tc.want) {
			t.Errorf("%s: %+v, want %d %q", tc.name, ref, tc.status, tc.want)
		}
	}
	big := zipOf(t, map[string]string{"big": strings.Repeat("z", MaxArtifactFile+1)})
	if _, ref := fromZip(big, "big"); ref == nil || !strings.Contains(ref.reason, "over the") {
		t.Errorf("a file over the cap: %+v", ref)
	}
}
