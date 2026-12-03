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

	"github.com/mr-wheelkers/daleq/internal/client"
	_ "github.com/mr-wheelkers/daleq/internal/plugins/shell"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
	"github.com/mr-wheelkers/daleq/internal/suptest"
)

func startDaemon(t *testing.T) client.Client {
	t.Helper()
	return startDaemonWith(t, server.Config{PollMillis: 30})
}

func startDaemonWith(t *testing.T, cfg server.Config) client.Client {
	t.Helper()
	suptest.Attach(t)
	root, err := os.MkdirTemp("", "tm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	p := store.Paths{Root: root}
	d, err := server.New(p, cfg, func(p store.Paths, id string) (int, error) {
		go suptest.Run(p, id, supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 200 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second})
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

func TestAsTextKeepsShellCharacters(t *testing.T) {
	text, err := asText(summary{Cmd: "a && b > c <d>"})
	if err != nil || !strings.Contains(text, `"cmd": "a && b > c <d>"`) {
		t.Fatalf("%v %s", err, text)
	}
}

func TestPipelinesFailWithPipefail(t *testing.T) {
	if proc.PipefailShell() == "" && suptest.Shell() == "" { // on Windows the jobs of these tests run under sh
		t.Skip("no shell here supports pipefail (neither /bin/sh nor bash)")
	}
	cl := startDaemon(t)
	s := newSession(t, cl)
	dir := t.TempDir()
	run := func(args map[string]any) map[string]any {
		t.Helper()
		args["cwd"], args["wait_sec"], args["key"] = dir, 10, "-"
		out, isErr := s.tool("daleq_submit", args)
		if isErr {
			t.Fatalf("%v", out)
		}
		return out
	}
	if out := run(map[string]any{"cmd": "sh -c 'echo --- FAIL: TestX; exit 3' 2>&1 | tail -5"}); out["state"] != "failed" || out["exit_code"].(float64) != 3 {
		t.Fatalf("a failing command piped into tail must fail the job: %v", out)
	}
	out := run(map[string]any{"cmd": "sh -c 'echo --- FAIL: TestX; exit 3' 2>&1 | tail -5", "pipefail": false})
	if out["state"] != "succeeded" || !strings.Contains(out["warning"].(string), "--- FAIL") {
		t.Fatalf("pipefail=false: tail's status, with a warning about the FAIL line: %v", out)
	}
	if out := run(map[string]any{"cmd": "echo all fine | cat"}); out["state"] != "succeeded" || out["warning"] != nil {
		t.Fatalf("%v", out)
	}
	out = run(map[string]any{"cmd": "yes | head -1"})
	if out["state"] != "failed" || !strings.Contains(out["next"].(string), "SIGPIPE") {
		t.Fatalf("yes | head under pipefail: %v", out)
	}
}

func TestFailedJobHighlights(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	dir := t.TempDir()
	run := func(cmd string) map[string]any {
		t.Helper()
		out, isErr := s.tool("daleq_submit", map[string]any{"cmd": cmd, "cwd": dir, "wait_sec": 10, "key": "-"})
		if isErr || out["state"] != "failed" {
			t.Fatalf("%v", out)
		}
		return out
	}
	// The first failure is 50 lines above the end: it is not in the tail, so highlights show it.
	out := run(`echo "=== RUN TestX"; echo "--- FAIL: TestX (0.01s)"; echo "    x_test.go:42: got 1, want 2"; ` +
		`for i in $(seq 50); do echo "  goroutine frame $i"; done; exit 1`)
	h, _ := out["highlights"].([]any)
	if len(h) != 2 || h[0] != "14: --- FAIL: TestX (0.01s)" || h[1] != "38:     x_test.go:42: got 1, want 2" {
		t.Fatalf("highlights %q", h)
	}
	// A failure already in the tail is not repeated.
	if out := run(`echo "--- FAIL: TestY"; exit 1`); out["highlights"] != nil || out["tail"] != "--- FAIL: TestY" {
		t.Fatalf("%v", out)
	}
	if out := run(`exit 2`); !strings.Contains(out["next"].(string), "no output") {
		t.Fatalf("%v", out)
	}
}

func TestMCPFlow(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	init := s.call("initialize", map[string]any{"protocolVersion": "2025-06-18"})["result"].(map[string]any)
	if init["protocolVersion"] != "2025-06-18" || !strings.Contains(init["instructions"].(string), "daleq_wait") {
		t.Fatalf("%v", init)
	}
	tools := s.call("tools/list", nil)["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 11 { // submit, tasks, wait, status, fetch, cancel, keep, logs, lease, release, list
		t.Fatalf("%d tools", len(tools))
	}
	dir := t.TempDir() // a git work tree, so a finished success can be reused
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}

	done, _ := s.tool("daleq_submit", map[string]any{"cmd": "echo one; echo two", "cwd": dir, "wait_sec": 10})
	if done["state"] != "succeeded" || done["tail"] != "one\ntwo" || done["finished_at"] == nil || done["exit_code"].(float64) != 0 {
		t.Fatalf("%v", done)
	}
	if done["submitted_at"] != nil || strings.Contains(done["finished_at"].(string), ".") {
		t.Fatalf("finished jobs show whole-second times and no submitted_at: %v", done)
	}
	g, _ := s.tool("daleq_logs", map[string]any{"ref": done["id"], "grep": "^tw"})
	if g["text"] != "4: two\n" || g["matches"].(float64) != 1 || g["more"] != false {
		t.Fatalf("grep: %v", g)
	}
	if bad, isErr := s.tool("daleq_logs", map[string]any{"ref": done["id"], "grep": "("}); !isErr || !strings.Contains(bad["error"].(string), "grep") {
		t.Fatalf("a bad regexp should be an error: %v", bad)
	}
	again, _ := s.tool("daleq_submit", map[string]any{"cmd": "echo one; echo two", "cwd": dir})
	if again["attached"] != true || again["id"] != done["id"] || !strings.Contains(again["next"].(string), "earlier run") {
		t.Fatalf("resubmit should attach: %v", again)
	}
	if err := os.WriteFile(filepath.Join(dir, "edited.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rerun, _ := s.tool("daleq_submit", map[string]any{"cmd": "echo one; echo two", "cwd": dir, "wait_sec": 10})
	if rerun["id"] == done["id"] || rerun["previous"] == nil ||
		!strings.HasPrefix(rerun["previous"].(string), done["id"].(string)+" (succeeded") ||
		!strings.Contains(rerun["previous"].(string), "source changed") {
		t.Fatalf("a rerun after an edit names the previous run and why: %v", rerun)
	}

	long, _ := s.tool("daleq_submit", map[string]any{"cmd": "echo started; sleep 30", "cwd": dir})
	w, _ := s.tool("daleq_wait", map[string]any{"ref": long["id"], "max_seconds": 1})
	if w["state"] != "running" || !strings.Contains(w["next"].(string), "daleq_wait") || w["tail"] != "started" {
		t.Fatalf("%v", w)
	}
	logs, _ := s.tool("daleq_logs", map[string]any{"ref": long["id"]})
	if logs["text"] != "started\n" {
		t.Fatalf("%v", logs)
	}
	s.tool("daleq_cancel", map[string]any{"ref": long["id"]})
	w, _ = s.tool("daleq_wait", map[string]any{"ref": long["id"], "max_seconds": 10})
	if w["state"] != "cancelled" {
		t.Fatalf("%v", w)
	}

	if _, isErr := s.tool("daleq_status", map[string]any{"ref": "nope"}); !isErr {
		t.Fatal("unknown job should be a tool error")
	}
	list := s.call("tools/call", map[string]any{"name": "daleq_list", "arguments": map[string]any{}})
	if !strings.Contains(list["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "cancelled") {
		t.Fatal("list")
	}
	if s.call("bogus/method", nil)["error"] == nil {
		t.Fatal("unknown method should be a JSON-RPC error")
	}
}

func TestMCPLeaseIsRenewedByCallsAndReleasedWhenTheSessionEnds(t *testing.T) {
	healed := filepath.Join(t.TempDir(), "healed")
	pools, _ := json.Marshal(map[string]any{"phones": map[string]any{"slots": []string{"p-a"}, "heal": suptest.HostEcho("$DALEQ_SLOT", healed)}})
	cl := startDaemonWith(t, server.Config{PollMillis: 30, Plugins: map[string]json.RawMessage{"shell": pools}})
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CLAUDE_SESSION_ID", "sess-42") // the older name still works
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	served := make(chan struct{})
	go func() { Serve(cl, inR, outW); outW.Close(); close(served) }()
	s := &session{t: t, in: inW, out: bufio.NewScanner(outR)}

	l, isErr := s.tool("daleq_lease", map[string]any{"pool": "phones", "note": "screenshots"})
	if isErr || l["slot_id"] != "p-a" || l["env_var"] != "DALEQ_SLOT_PHONES" || l["holder"] != "sess-42" || !strings.Contains(l["next"].(string), "daleq_release") {
		t.Fatalf("%v", l)
	}
	id := l["id"].(string)
	if busy, isErr := s.tool("daleq_lease", map[string]any{"pool": "phones"}); !isErr || !strings.Contains(busy["error"].(string), "no free slot") {
		t.Fatalf("%v", busy)
	}
	s.call("tools/call", map[string]any{"name": "daleq_list", "arguments": map[string]any{}}) // any call renews the leases this server holds
	res, err := cl.Call(server.Request{Op: server.OpLeases})
	if err != nil || len(res.Leases) != 1 || res.Leases[0].Renewals < 2 {
		t.Fatalf("%v %+v", err, res.Leases)
	}
	if r, isErr := s.tool("daleq_lease", map[string]any{"renew": id}); isErr || r["id"] != id {
		t.Fatalf("%v", r)
	}

	inW.Close() // the session ends: its leases go back and the slot is healed
	<-served
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, _ := cl.Call(server.Request{Op: server.OpPools})
		if sl := res.Pools["phones"].Slots[0]; sl.State == "ready" && sl.Lease == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%+v", res.Pools["phones"].Slots[0])
		}
		time.Sleep(20 * time.Millisecond)
	}
	if data, _ := os.ReadFile(healed); strings.TrimSpace(string(data)) != "p-a" {
		t.Fatalf("heal log %q", data)
	}
	res, _ = cl.Call(server.Request{Op: server.OpLeases})
	if len(res.Leases) != 1 || res.Leases[0].End != "released" {
		t.Fatalf("%+v", res.Leases)
	}
}

func TestSubmitAppliesProjectConfig(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".daleq.toml"), []byte("[env]\nPROJECT_TOOL = \"{{root}}/tool\"\n[defaults]\nweight = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, isErr := s.tool("daleq_submit", map[string]any{"cmd": "echo \"tool=$PROJECT_TOOL\"", "cwd": dir, "wait_sec": 10, "key": "-"})
	if isErr || out["state"] != "succeeded" {
		t.Fatalf("%v", out)
	}
	if !strings.Contains(out["tail"].(string), "tool="+dir+"/tool") {
		t.Fatalf("the job did not get the project's variable: %v", out)
	}
	names, _ := out["project_env"].([]any)
	if len(names) != 1 || names[0] != "PROJECT_TOOL" {
		t.Fatalf("project_env = %v", out["project_env"])
	}
	if res, err := cl.Call(server.Request{Op: server.OpStatus, Ref: out["id"].(string)}); err != nil || res.Job.Request.Weight != 2 {
		t.Fatalf("defaults not applied: %v %+v", err, res)
	}
	if err := os.WriteFile(filepath.Join(dir, ".daleq.toml"), []byte("[defaults]\nweight = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, isErr := s.tool("daleq_submit", map[string]any{"cmd": "true", "cwd": dir}); !isErr {
		t.Fatalf("a broken config must stop the submit: %v", out)
	}
}

func TestTasksOverMCP(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	dir := t.TempDir()
	toml := "[tasks.hello]\ncmd = \"echo hello\"\ndescription = \"says hello\"\n"
	if err := os.WriteFile(filepath.Join(dir, ".daleq.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	res := s.call("tools/call", map[string]any{"name": "daleq_tasks", "arguments": map[string]any{"cwd": dir}})["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, `"name": "hello"`) || !strings.Contains(text, "says hello") {
		t.Fatalf("daleq_tasks: %s", text)
	}
	out, isErr := s.tool("daleq_submit", map[string]any{"task": "hello", "task_args": "world", "cwd": dir, "wait_sec": 10, "key": "-"})
	if isErr || out["state"] != "succeeded" || out["task"] != "hello" || !strings.Contains(out["tail"].(string), "hello world") {
		t.Fatalf("%v", out)
	}
	if out, isErr := s.tool("daleq_submit", map[string]any{"task": "hello", "cmd": "echo x", "cwd": dir}); !isErr {
		t.Fatalf("task and cmd together must be refused: %v", out)
	}
	if out, isErr := s.tool("daleq_submit", map[string]any{"task": "nope", "cwd": dir}); !isErr {
		t.Fatalf("an unknown task must be refused: %v", out)
	}
}

func TestSubmitResultNamesCwdAndCappedValues(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	dir := t.TempDir()
	out, isErr := s.tool("daleq_submit", map[string]any{"cmd": "true", "cwd": dir, "key": "-", "timeout_sec": 86400, "wait_sec": 10})
	if isErr || out["cwd"] != dir {
		t.Fatalf("%v", out)
	}
	adj, _ := out["adjusted"].([]any)
	if len(adj) != 1 || !strings.Contains(adj[0].(string), "86400") || !strings.Contains(adj[0].(string), "21600") {
		t.Fatalf("adjusted %v", out["adjusted"])
	}
	if out, isErr := s.tool("daleq_submit", map[string]any{"cmd": "true", "cwd": dir, "timeout": 5}); !isErr || !strings.Contains(out["error"].(string), "unknown argument timeout") {
		t.Fatalf("%v", out)
	}
	if out, isErr := s.tool("daleq_wait", map[string]any{"id": "x"}); !isErr || !strings.Contains(out["error"].(string), "valid arguments: max_seconds, ref, until_ready") {
		t.Fatalf("%v", out)
	}
}

func TestHighlightsPreferErrorsToWarnings(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	cmd := `for i in $(seq 15); do echo "file.c:$i:3: warning: unused variable [-Wunused]"; done; ` +
		`echo "file.c:20:5: error: expected ';'"; for i in $(seq 40); do echo "  context $i"; done; exit 1`
	out, isErr := s.tool("daleq_submit", map[string]any{"cmd": cmd, "cwd": t.TempDir(), "key": "-", "wait_sec": 10})
	if isErr || out["state"] != "failed" {
		t.Fatalf("%v", out)
	}
	h, _ := out["highlights"].([]any)
	if len(h) != 1 || !strings.HasSuffix(h[0].(string), "file.c:20:5: error: expected ';'") {
		t.Fatalf("highlights %q", h)
	}
}

func TestReadyJobSaysWhenItStops(t *testing.T) {
	cl := startDaemon(t)
	s := newSession(t, cl)
	out, isErr := s.tool("daleq_submit", map[string]any{"cmd": "echo listening on 1; sleep 30", "cwd": t.TempDir(), "kind": "io",
		"ready_on": "listening on", "timeout_sec": 60, "wait_sec": 10})
	if isErr || out["state"] != "ready" || out["stops_at"] == nil || !strings.Contains(out["next"].(string), "timeout_sec (60)") {
		t.Fatalf("%v", out)
	}
	s.tool("daleq_cancel", map[string]any{"ref": out["id"]})
}
