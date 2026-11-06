// Package mcp exposes daleq to Claude Code as an MCP server on stdio (JSON-RPC 2.0, one message per line).
// Every tool returns at once or after a bounded wait (≤120s), so an agent never blocks on a process.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/server"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

const instructions = `daleq runs commands in the background under watchdogs and keeps their output and outcome on disk.
Use it instead of running long or waiting commands (builds, test suites, installs, downloads, dev servers, polling,
anything over ~1 minute) in Bash. daleq_submit returns a job id at once; daleq_wait blocks at most 120s and returns
the current state, so call it again while the state is queued/running. Results survive your cooldowns: after a
break, daleq_status/daleq_wait with the same id (or resubmit the same command: it attaches) instead of rerunning.
Use kind=io for downloads, servers and polling; ready_on for servers ("listening on"); fail_on for fatal errors.`

// Serve answers MCP requests from in until it is closed.
func Serve(cl client.Client, in io.Reader, out io.Writer) error {
	var wmu sync.Mutex
	write := func(r rpcResponse) {
		data, _ := json.Marshal(r)
		wmu.Lock()
		defer wmu.Unlock()
		out.Write(append(data, '\n'))
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var wg sync.WaitGroup
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			write(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
			continue
		}
		if len(req.ID) == 0 { // a notification: nothing to answer
			continue
		}
		wg.Add(1)
		go func(req rpcRequest) { // waits may take a while; keep answering other calls
			defer wg.Done()
			res, rerr := handle(cl, req)
			write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr})
		}(req)
	}
	wg.Wait()
	return sc.Err()
}

func handle(cl client.Client, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "daleq", "version": server.Version},
			"instructions":    instructions,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": tools()}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, "bad params"}
		}
		text, err := call(cl, p.Name, p.Arguments)
		if err != nil {
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": "error: " + err.Error()}}, "isError": true}, nil
		}
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}, nil
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any { return map[string]any{"type": "integer", "description": desc} }
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

var refProp = str("Job id, idempotency key, or a unique part of the id")

func tools() []any {
	return []any{
		map[string]any{
			"name": "daleq_submit",
			"description": "Queue a shell command to run in the background under watchdogs. Returns at once with a job id " +
				"(or after wait_sec, at most 120). Resubmitting the same command in the same unchanged tree attaches to the " +
				"running or successfully finished job instead of rerunning it.",
			"inputSchema": obj(map[string]any{
				"cmd":              str("Shell command (sh -c; cmd /C on Windows). Runs with stdin closed and CI=true."),
				"cwd":              str("Absolute working directory; default: the project directory"),
				"kind":             map[string]any{"type": "string", "enum": []string{"cpu", "io"}, "description": "cpu: builds/tests (weighted pool); io: downloads, servers, polling"},
				"weight":           num("CPU budget units, e.g. 4 for a full build, 1 for lint (default 1)"),
				"priority":         num("Higher runs first (default 0); waiting jobs gain priority over time"),
				"key":              str("Idempotency key; default derived from cmd+cwd+env and the source tree. \"-\" disables."),
				"force":            boolean("Run again even if the key matches a finished success"),
				"timeout_sec":      num("Wall-clock limit (default 1800)"),
				"idle_timeout_sec": num("Kill after this long without output (default 600, 0 = off)"),
				"fail_on":          str("Regex on output that ends the job as failed (e.g. a fatal error line)"),
				"ready_on":         str("Regex on output that marks the job ready but keeps it running (e.g. \"listening on\")"),
				"locks": map[string]any{"type": "array", "description": "Named locks held while running",
					"items": obj(map[string]any{"name": str("Lock name, e.g. repo/node_modules"),
						"mode": map[string]any{"type": "string", "enum": []string{"exclusive", "shared"}}}, "name")},
				"resources": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer", "minimum": 1},
					"description": "Slots of plugin resource pools to lease while running, e.g. {\"sim\": 1} (daleq pools lists them); plugin jobs usually fill this in themselves"},
				"env":      map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Extra environment variables"},
				"label":    str("Short label shown in listings"),
				"wait_sec": num("Wait up to this long (max 120) for the job to finish before returning"),
				"notify":   str("Shell command run when the job ends (DALEQ_ID, DALEQ_STATE, DALEQ_EXIT… in env), retried with backoff. \"claude\" resumes your session with a one-line report (needs session)."),
				"session":  str("Your Claude Code session id, for notify=\"claude\""),
				"plugin":   str("Run a plugin job type instead of cmd (cmd may then be empty), e.g. \"ios\""),
				"args":     map[string]any{"type": "object", "description": "Arguments of the plugin job"},
			}),
		},
		map[string]any{
			"name":        "daleq_wait",
			"description": "Wait for a job to finish (or become ready), at most max_seconds (≤120, default 60). Returns its state; call again while it is queued or running.",
			"inputSchema": obj(map[string]any{"ref": refProp, "max_seconds": num("At most 120 (default 60)"),
				"until_ready": boolean("Also return when a ready_on job becomes ready")}, "ref"),
		},
		map[string]any{
			"name":        "daleq_status",
			"description": "A job's current state, timestamps (submitted/started/ready/finished, UTC), exit code, kill reason, and the last output lines once finished.",
			"inputSchema": obj(map[string]any{"ref": refProp}, "ref"),
		},
		map[string]any{
			"name":        "daleq_logs",
			"description": "Read a job's output: tail_lines for the end, or offset (+max_bytes) to read incrementally; pass next_offset back to continue.",
			"inputSchema": obj(map[string]any{"ref": refProp, "offset": num("Byte offset to read from"),
				"max_bytes": num("Default 16384, max 1048576"), "tail_lines": num("Return only the last N lines")}, "ref"),
		},
		map[string]any{
			"name":        "daleq_cancel",
			"description": "Cancel a job by id or key: a queued job is dropped, a running one has its whole process tree stopped.",
			"inputSchema": obj(map[string]any{"ref": refProp}, "ref"),
		},
		map[string]any{
			"name":        "daleq_list",
			"description": "Active jobs and recently finished ones.",
			"inputSchema": obj(map[string]any{"all": boolean("Include every finished job"), "limit": num("Finished jobs to include (default 10)")}),
		},
	}
}

// summary is what tools return about a job: everything needed to act, nothing more.
type summary struct {
	ID           string          `json:"id"`
	Key          string          `json:"key,omitempty"`
	State        model.State     `json:"state"`
	Attached     bool            `json:"attached,omitempty"`
	Position     *int            `json:"queue_position,omitempty"`
	ExitCode     *int            `json:"exit_code,omitempty"`
	KillReason   string          `json:"kill_reason,omitempty"`
	SubmittedAt  time.Time       `json:"submitted_at"`
	StartedAt    *time.Time      `json:"started_at,omitempty"`
	ReadyAt      *time.Time      `json:"ready_at,omitempty"`
	FinishedAt   *time.Time      `json:"finished_at,omitempty"`
	DurationSec  *float64        `json:"duration_sec,omitempty"`
	LastOutputAt *time.Time      `json:"last_output_at,omitempty"`
	LogSize      int64           `json:"log_bytes"`
	LogDropped   int64           `json:"log_dropped_bytes,omitempty"`
	Cmd          string          `json:"cmd"`
	Tail         string          `json:"tail,omitempty"`
	Phase        string          `json:"phase,omitempty"`
	Progress     *model.Progress `json:"progress,omitempty"` // real counts (tests done/total); total 0 = unknown
	Slots        []model.SlotRef `json:"slots,omitempty"`
	Result       json.RawMessage `json:"result,omitempty"`
	Next         string          `json:"next,omitempty"`
}

func summarize(v model.View) summary {
	s := summary{ID: v.ID, Key: v.Key, State: v.State, Attached: v.Attached, Position: v.Position, ExitCode: v.ExitCode,
		KillReason: v.KillReason, SubmittedAt: v.SubmittedAt, StartedAt: v.StartedAt, ReadyAt: v.ReadyAt,
		FinishedAt: v.FinishedAt, LastOutputAt: v.LastOutputAt, LogSize: v.LogSize, LogDropped: v.LogDropped, Cmd: v.Request.Cmd, Tail: v.Tail,
		Phase: v.Phase, Progress: v.Progress, Slots: v.Slots, Result: v.Result}
	if v.DurationSec != nil {
		d := float64(int(*v.DurationSec*10)) / 10
		s.DurationSec = &d
	}
	switch v.State {
	case model.Queued, model.Running:
		s.Next = fmt.Sprintf("still %s: call daleq_wait {\"ref\":%q} again (or daleq_logs to peek)", v.State, v.ID)
	case model.Ready:
		s.Next = "ready and still running; daleq_cancel when done with it"
	case model.Succeeded:
	default:
		s.Next = "see tail / kill_reason; daleq_logs for the full output"
	}
	return s
}

func asText(v any) (string, error) {
	data, err := json.MarshalIndent(v, "", " ")
	return string(data), err
}

func call(cl client.Client, name string, raw json.RawMessage) (string, error) {
	var a struct {
		model.Request
		Ref        string `json:"ref"`
		WaitSec    int    `json:"wait_sec"`
		MaxSeconds int    `json:"max_seconds"`
		UntilReady bool   `json:"until_ready"`
		Offset     int64  `json:"offset"`
		MaxBytes   int64  `json:"max_bytes"`
		TailLines  int    `json:"tail_lines"`
		All        bool   `json:"all"`
		Limit      int    `json:"limit"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return "", fmt.Errorf("bad arguments: %v", err)
		}
	}
	bounded := func(sec, def int) float64 {
		if sec <= 0 {
			sec = def
		}
		if sec > 120 {
			sec = 120
		}
		return float64(sec)
	}
	switch name {
	case "daleq_submit":
		r := a.Request
		if r.Cwd == "" {
			r.Cwd, _ = os.Getwd()
		}
		if r.Session == "" {
			r.Session = os.Getenv("CLAUDE_SESSION_ID")
		}
		res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &r})
		if err != nil {
			return "", err
		}
		v := *res.Job
		if a.WaitSec > 0 && !v.State.Terminal() {
			w, err := cl.Call(server.Request{Op: server.OpWait, Ref: v.ID, MaxWaitSec: bounded(a.WaitSec, 0), UntilReady: r.ReadyOn != ""})
			if err != nil {
				return "", err
			}
			attached := v.Attached
			v = *w.Job
			v.Attached = attached
		}
		return asText(summarize(v))
	case "daleq_wait":
		res, err := cl.Call(server.Request{Op: server.OpWait, Ref: a.Ref, MaxWaitSec: bounded(a.MaxSeconds, 60), UntilReady: a.UntilReady})
		if err != nil {
			return "", err
		}
		return asText(summarize(*res.Job))
	case "daleq_status":
		res, err := cl.Call(server.Request{Op: server.OpStatus, Ref: a.Ref})
		if err != nil {
			return "", err
		}
		return asText(summarize(*res.Job))
	case "daleq_cancel":
		res, err := cl.Call(server.Request{Op: server.OpCancel, Ref: a.Ref})
		if err != nil {
			return "", err
		}
		return asText(summarize(*res.Job))
	case "daleq_logs":
		if a.MaxBytes <= 0 {
			a.MaxBytes = 16 * 1024
		}
		res, err := cl.Call(server.Request{Op: server.OpLogs, Ref: a.Ref, Offset: a.Offset, MaxBytes: a.MaxBytes, TailLines: a.TailLines})
		if err != nil {
			return "", err
		}
		return asText(res.Logs)
	case "daleq_list":
		res, err := cl.Call(server.Request{Op: server.OpList, All: a.All, Limit: a.Limit})
		if err != nil {
			return "", err
		}
		out := make([]summary, 0, len(res.Jobs))
		for _, v := range res.Jobs {
			s := summarize(v)
			s.Next = ""
			out = append(out, s)
		}
		return asText(out)
	}
	return "", fmt.Errorf("unknown tool %s", name)
}
