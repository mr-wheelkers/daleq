//go:build !windows

package mcp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestLogsTimeWindowAndContextOverMCP(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	done, _ := s.tool("daleq_submit", map[string]any{"cmd": "echo early; sleep 1.2; echo late; echo end", "cwd": t.TempDir(), "wait_sec": 20})
	if done["state"] != "succeeded" {
		t.Fatalf("%v", done)
	}
	id := done["id"]

	all, _ := s.tool("daleq_logs", map[string]any{"ref": id, "since": "+0s"})
	w, _ := all["window"].(map[string]any)
	if all["text"] != "early\nlate\nend\n" || w == nil || w["from"].(float64) != 0 || w["to"].(float64) != 15 || w["first_output"] == nil {
		t.Fatalf("%v", all)
	}
	// The window's own words for a time are accepted back: the last output on, then everything before it.
	last, first := w["last_output"], w["first_output"]
	got, _ := s.tool("daleq_logs", map[string]any{"ref": id, "since": last})
	if got["text"] != "late\nend\n" || got["eof"] != true {
		t.Fatalf("%v", got)
	}
	if got, _ = s.tool("daleq_logs", map[string]any{"ref": id, "until": first, "tail_lines": 5}); got["text"] != "early" {
		t.Fatalf("%v", got)
	}
	g, _ := s.tool("daleq_logs", map[string]any{"ref": id, "grep": "late", "context": 1})
	if g["text"] != "0- early\n6: late\n11- end\n" || g["matches"].(float64) != 1 {
		t.Fatalf("%v", g)
	}
	if g, _ = s.tool("daleq_logs", map[string]any{"ref": id, "grep": "late", "context": 1, "context_after": 0}); g["text"] != "0- early\n6: late\n" {
		t.Fatalf("%v", g)
	}
	if g, _ = s.tool("daleq_logs", map[string]any{"ref": id, "grep": "late", "context_before": 1, "since": last}); g["text"] != "6: late\n" || g["window"] == nil {
		t.Fatalf("%v", g)
	}
	// The cap holds with context: a small max_bytes gives the match and what fits, and says there is more.
	if g, _ = s.tool("daleq_logs", map[string]any{"ref": id, "grep": "e", "context": 5, "max_bytes": 20}); len(g["text"].(string)) > 20 || g["more"] != true {
		t.Fatalf("%v", g)
	}

	for want, args := range map[string]map[string]any{
		"pass grep too":            {"ref": id, "context": 2},
		"context is 0 to 100":      {"ref": id, "grep": "x", "context": 101},
		"since: cannot read":       {"ref": id, "since": "a while ago"},
		"unknown argument before":  {"ref": id, "grep": "x", "before": 2},
		"unknown argument sinse":   {"ref": id, "sinse": "2m"},
		"valid arguments: context": {"ref": id, "from": "2m"},
	} {
		if out, isErr := s.tool("daleq_logs", args); !isErr || !strings.Contains(out["error"].(string), want) {
			t.Errorf("%v: %v", args, out)
		}
	}
	// A job from before the index.
	if err := os.Remove(cl.Paths.LogIndex(id.(string))); err != nil {
		t.Fatal(err)
	}
	if out, isErr := s.tool("daleq_logs", map[string]any{"ref": id, "since": "2m"}); !isErr || !strings.Contains(out["error"].(string), "has no times") {
		t.Fatalf("%v", out)
	}
	if out, _ := s.tool("daleq_logs", map[string]any{"ref": id, "tail_lines": 1}); out["text"] != "end" {
		t.Fatalf("%v", out)
	}
}

func TestLogsSchemaNamesTheNewArguments(t *testing.T) {
	for _, raw := range []string{
		`{"ref":"x","since":"2m","until":"+90s"}`,
		`{"ref":"x","grep":"FAIL","context":3,"context_before":1,"context_after":5}`,
	} {
		if _, err := checkArgs("daleq_logs", json.RawMessage(raw)); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
	// Submit's "after" (job refs) is not a logs argument, and the other way round.
	if _, err := checkArgs("daleq_logs", json.RawMessage(`{"ref":"x","after":["y"]}`)); err == nil {
		t.Error("after is not a daleq_logs argument")
	}
	if _, err := checkArgs("daleq_submit", json.RawMessage(`{"cmd":"x","since":"2m"}`)); err == nil {
		t.Error("since is not a daleq_submit argument")
	}
}
