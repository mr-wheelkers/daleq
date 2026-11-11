package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckArgsRefusesUnknownAndMissingArguments(t *testing.T) {
	_, err := checkArgs("daleq_submit", json.RawMessage(`{"cmd":"make","timeout":5,"idle_timeout":7}`))
	if err == nil || !strings.Contains(err.Error(), "unknown argument idle_timeout, timeout for daleq_submit") ||
		!strings.Contains(err.Error(), "timeout_sec") || !strings.Contains(err.Error(), "idle_timeout_sec") {
		t.Fatalf("%v", err)
	}
	if _, err := checkArgs("daleq_wait", json.RawMessage(`{"id":"x"}`)); err == nil || !strings.Contains(err.Error(), "unknown argument id") {
		t.Fatalf("%v", err)
	}
	for _, raw := range []string{`{}`, `{"ref":""}`, ``, `null`} {
		if _, err := checkArgs("daleq_status", json.RawMessage(raw)); err == nil || err.Error() != "ref is required" {
			t.Fatalf("%s: %v", raw, err)
		}
	}
	if _, err := checkArgs("daleq_submit", json.RawMessage(`{"cmd":"make","cwd":"/x","timeout_sec":60,"env":{"A":"1"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := checkArgs("daleq_list", nil); err != nil {
		t.Fatal(err)
	}
	// wait_sec is what daleq_submit calls it: daleq_wait takes it for max_seconds.
	got, err := checkArgs("daleq_wait", json.RawMessage(`{"ref":"x","wait_sec":30}`))
	var m map[string]any
	if err != nil || json.Unmarshal(got, &m) != nil || m["max_seconds"] != float64(30) || m["wait_sec"] != nil {
		t.Fatalf("%v %s", err, got)
	}
}
