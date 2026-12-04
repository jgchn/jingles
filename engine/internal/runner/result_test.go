package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRenderPrompt(t *testing.T) {
	values := map[string]string{"JINGLES_WORKTREE": "/wt", "JINGLES_GRANT": "may: pr.review"}
	for _, tc := range []struct{ in, want string }{
		{"Code at $JINGLES_WORKTREE.", "Code at /wt."},
		{"Code at ${JINGLES_WORKTREE}x.", "Code at /wtx."},
		{"`$$JINGLES_WORKTREE` is `$JINGLES_WORKTREE`", "`$JINGLES_WORKTREE` is `/wt`"},
		{"Cost: $$5, $OTHER, ${OTHER}, $ alone, $1.", "Cost: $5, $OTHER, ${OTHER}, $ alone, $1."},
		{"Grant:\n$JINGLES_GRANT\n", "Grant:\nmay: pr.review\n"},
	} {
		if got := RenderPrompt(tc.in, values); got != tc.want {
			t.Errorf("RenderPrompt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseResultLine(t *testing.T) {
	states := []string{"READY", "CONTINUE", "BLOCKED"}
	for _, tc := range []struct {
		text, keyword   string
		ok              bool
		line, st, detai string
	}{
		{"Review posted.\n**VERDICT: READY (clean)**", "VERDICT", true, "VERDICT: READY (clean)", "READY", "clean"},
		{"STATUS: BLOCKED (conflict)", "STATUS", true, "STATUS: BLOCKED (conflict)", "BLOCKED", "conflict"},
		{"> `VERDICT: CONTINUE`\n", "VERDICT", true, "VERDICT: CONTINUE", "CONTINUE", ""},
		// The last valid line wins; lines with an unknown state or keyword are skipped.
		{"VERDICT: READY\nVERDICT: CONTINUE (two)\nVERDICT: MAYBE", "VERDICT", true, "VERDICT: CONTINUE (two)", "CONTINUE", "two"},
		{"STATUS: BLOCKED (conflict)", "VERDICT", false, "", "", ""},
		{"VERDICT: READYISH", "VERDICT", false, "", "", ""},
		{"I think VERDICT: READY", "VERDICT", false, "", "", ""},
		{"", "VERDICT", false, "", "", ""},
	} {
		got, ok := ParseResultLine(tc.text, tc.keyword, states)
		if ok != tc.ok || got.Line != tc.line || got.State != tc.st || got.Detail != tc.detai {
			t.Errorf("ParseResultLine(%q, %s) = %+v %v", tc.text, tc.keyword, got, ok)
		}
	}
}

func TestLastResultEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	writeFile(t, path, `{"type":"system"}
not json
{"type":"result","result":"first"}
{"type":"result","result":"VERDICT: READY","total_cost_usd":1.25}
{"type":"res`)
	ev, err := lastResultEvent(path)
	if err != nil || ev == nil || ev.Result != "VERDICT: READY" || *ev.TotalCostUSD != 1.25 {
		t.Fatalf("lastResultEvent = %+v, %v", ev, err)
	}
	writeFile(t, path, "{\"type\":\"system\"}\n")
	if ev, err := lastResultEvent(path); ev != nil || err != nil {
		t.Errorf("no result event: %+v %v", ev, err)
	}
	if _, err := lastResultEvent(filepath.Join(t.TempDir(), "none")); !os.IsNotExist(err) {
		t.Errorf("missing transcript: %v", err)
	}
}

func TestShebang(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   []string
	}{
		{"#!/bin/sh\necho", []string{"/bin/sh"}},
		{"#! /usr/bin/env python3\n", []string{"/usr/bin/env", "python3"}},
		{"#!/usr/bin/env -S python3 -u\n", []string{"/usr/bin/env", "-S python3 -u"}},
	} {
		got, err := Shebang(tc.script)
		if err != nil || len(got) != len(tc.want) || got[0] != tc.want[0] || (len(got) > 1 && got[1] != tc.want[1]) {
			t.Errorf("Shebang(%q) = %q, %v", tc.script, got, err)
		}
	}
	for _, bad := range []string{"", "echo hi\n", "#!\n", "  #!/bin/sh\n"} {
		if _, err := Shebang(bad); err == nil {
			t.Errorf("Shebang(%q) accepted", bad)
		}
	}
}
