//go:build !windows

package mcp

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/claude-the-dispatcher/internal/client"
	"github.com/mr-wheelkers/claude-the-dispatcher/internal/server"
	"github.com/mr-wheelkers/claude-the-dispatcher/internal/store"
	"github.com/mr-wheelkers/claude-the-dispatcher/internal/supervisor"
)

func startDaemon(t *testing.T) client.Client {
	t.Helper()
	root, err := os.MkdirTemp("", "tm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	t.Setenv("TASKD_SOCKET", filepath.Join(root, "s.sock"))
	p := store.Paths{Root: root}
	d, err := server.New(p, server.Config{PollMillis: 30}, func(p store.Paths, id string) (int, error) {
		go supervisor.Run(p, id, supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 200 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second})
		return os.Getpid(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d.SignalSupervisor = func(int) {}
	l, err := d.Serve(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	d.Start()
	t.Cleanup(func() { l.Close(); d.Stop() })
	return client.Client{Paths: p}
}

type session struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Scanner
	id  int
}

func (s *session) call(method string, params any) map[string]any {
	s.t.Helper()
	s.id++
	req := map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method}
	if params != nil {
		req["params"] = params
	}
	data, _ := json.Marshal(req)
	s.in.Write(append(data, '\n'))
	for s.out.Scan() {
		var res map[string]any
		if err := json.Unmarshal(s.out.Bytes(), &res); err != nil {
			s.t.Fatal(err)
		}
		if int(res["id"].(float64)) == s.id {
			return res
		}
	}
	s.t.Fatal("no response")
	return nil
}

func (s *session) tool(name string, args map[string]any) (map[string]any, bool) {
	s.t.Helper()
	res := s.call("tools/call", map[string]any{"name": name, "arguments": args})["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	isErr, _ := res["isError"].(bool)
	var out map[string]any
	if !isErr {
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			s.t.Fatalf("%v: %s", err, text)
		}
	} else {
		out = map[string]any{"error": text}
	}
	return out, isErr
}

func newSession(t *testing.T, cl client.Client) *session {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	go func() { Serve(cl, inR, outW); outW.Close() }()
	t.Cleanup(func() { inW.Close() })
	return &session{t: t, in: inW, out: bufio.NewScanner(outR)}
}

func TestMCPFlow(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	init := s.call("initialize", map[string]any{"protocolVersion": "2025-06-18"})["result"].(map[string]any)
	if init["protocolVersion"] != "2025-06-18" || !strings.Contains(init["instructions"].(string), "taskd_wait") {
		t.Fatalf("%v", init)
	}
	tools := s.call("tools/list", nil)["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("%d tools", len(tools))
	}
	dir := t.TempDir() // a git work tree, so a finished success can be reused
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}

	done, _ := s.tool("taskd_submit", map[string]any{"cmd": "echo one; echo two", "cwd": dir, "wait_sec": 10})
	if done["state"] != "succeeded" || done["tail"] != "one\ntwo" || done["finished_at"] == nil || done["exit_code"].(float64) != 0 {
		t.Fatalf("%v", done)
	}
	again, _ := s.tool("taskd_submit", map[string]any{"cmd": "echo one; echo two", "cwd": dir})
	if again["attached"] != true || again["id"] != done["id"] {
		t.Fatalf("resubmit should attach: %v", again)
	}

	long, _ := s.tool("taskd_submit", map[string]any{"cmd": "echo started; sleep 30", "cwd": dir})
	w, _ := s.tool("taskd_wait", map[string]any{"ref": long["id"], "max_seconds": 1})
	if w["state"] != "running" || !strings.Contains(w["next"].(string), "taskd_wait") {
		t.Fatalf("%v", w)
	}
	logs, _ := s.tool("taskd_logs", map[string]any{"ref": long["id"]})
	if logs["text"] != "started\n" {
		t.Fatalf("%v", logs)
	}
	s.tool("taskd_cancel", map[string]any{"ref": long["id"]})
	w, _ = s.tool("taskd_wait", map[string]any{"ref": long["id"], "max_seconds": 10})
	if w["state"] != "cancelled" {
		t.Fatalf("%v", w)
	}

	if _, isErr := s.tool("taskd_status", map[string]any{"ref": "nope"}); !isErr {
		t.Fatal("unknown job should be a tool error")
	}
	list := s.call("tools/call", map[string]any{"name": "taskd_list", "arguments": map[string]any{}})
	if !strings.Contains(list["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "cancelled") {
		t.Fatal("list")
	}
	if s.call("bogus/method", nil)["error"] == nil {
		t.Fatal("unknown method should be a JSON-RPC error")
	}
}
