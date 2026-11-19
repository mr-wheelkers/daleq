//go:build !windows

package mcp

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckArgsKnowsTheReadyProbes(t *testing.T) {
	if _, err := checkArgs("daleq_submit", json.RawMessage(`{"cmd":"serve","ready_http":"http://localhost:3000/health",
		"ready_tcp":"localhost:5432","ready_cmd":"pg_isready -q","ready_on":"listening"}`)); err != nil {
		t.Fatal(err)
	}
	_, err := checkArgs("daleq_submit", json.RawMessage(`{"cmd":"serve","ready_url":"http://localhost:3000/"}`))
	if err == nil || !strings.Contains(err.Error(), "unknown argument ready_url") || !strings.Contains(err.Error(), "ready_http") {
		t.Fatalf("%v", err)
	}
}

// stop cancels a server and waits until it is gone, so no `sleep 30` outlives the test.
func stop(s *session, id any) {
	s.tool("daleq_cancel", map[string]any{"ref": id})
	s.tool("daleq_wait", map[string]any{"ref": id, "max_seconds": 10})
}

func TestReadyProbeOverMCP(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// wait_sec returns at ready for a probe job, as it does for ready_on.
	out, isErr := s.tool("daleq_submit", map[string]any{"cmd": "sleep 30", "cwd": t.TempDir(), "kind": "io",
		"ready_tcp": l.Addr().String(), "timeout_sec": 60, "wait_sec": 10})
	if isErr || out["state"] != "ready" || out["ready_by"] != "ready_tcp" || out["ready_at"] == nil || out["stops_at"] == nil {
		t.Fatalf("%v", out)
	}
	for _, tool := range []string{"daleq_wait", "daleq_status"} {
		args := map[string]any{"ref": out["id"]}
		if tool == "daleq_wait" {
			args["until_ready"], args["max_seconds"] = true, 5
		}
		if got, isErr := s.tool(tool, args); isErr || got["state"] != "ready" || got["ready_by"] != "ready_tcp" {
			t.Fatalf("%s: %v", tool, got)
		}
	}
	stop(s, out["id"])

	out, isErr = s.tool("daleq_submit", map[string]any{"cmd": "sleep 30", "cwd": t.TempDir(), "ready_http": "http://example.com/"})
	if !isErr || !strings.Contains(out["error"].(string), "only reach this machine") {
		t.Fatalf("a probe of another host was accepted: %v", out)
	}
}

// A task's ready_cmd is a command the repository chose: the submit result shows it beside cmd.
func TestTaskReadyCmdIsShownOnSubmit(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".daleq.toml"), []byte("[tasks.serve]\ncmd = \"sleep 30\"\nready_cmd = \"true\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := s.tool("daleq_submit", map[string]any{"task": "serve", "cwd": dir, "wait_sec": 10})
	if isErr || out["ready_cmd"] != "true" || out["state"] != "ready" || out["ready_by"] != "ready_cmd" {
		t.Fatalf("%v", out)
	}
	stop(s, out["id"])
}
