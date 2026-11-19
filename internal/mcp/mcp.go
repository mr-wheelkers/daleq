// Package mcp exposes daleq to Claude Code as an MCP server on stdio (JSON-RPC 2.0, one message per line).
// Every tool returns at once or after a bounded wait (≤120s), so an agent never blocks on a process.
package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/project"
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
anything over ~1 minute) in Bash. When the project defines tasks (daleq_tasks), run those by name (task) rather
than guessing commands. daleq_submit returns a job id at once; daleq_wait blocks at most 120s and returns
the current state, so call it again while the state is queued/running. Pass cwd (your checkout) on every submit.
Results survive your cooldowns: after a break, daleq_status/daleq_wait with the same id (or resubmit the same
command: it attaches) instead of rerunning.
Use kind=io for downloads, servers and polling; ready_on for servers ("listening on"), or a ready probe when the
output says nothing reliable (ready_http, ready_tcp, ready_cmd); fail_on for fatal errors.
For hands-on device work (screenshots, driving a simulator's UI), daleq_lease takes a slot of a pool (e.g. sim, ipad, watch)
for you and gives its device id; every daleq call renews it, a quiet lease is handed to queued jobs and then ends,
and daleq_release gives it back to be reset.`

// held is the agent leases taken through this server. Every call to the daemon carries them, so whatever the
// agent does through daleq renews them; when the session ends (stdin closes) they are released.
type held struct {
	mu  sync.Mutex
	ids []string
}

func (h *held) list() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.ids...)
}

func (h *held) add(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ids = append(h.ids, id)
}

func (h *held) drop(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, x := range h.ids {
		if x == id {
			h.ids = append(h.ids[:i], h.ids[i+1:]...)
			return
		}
	}
}

// Serve answers MCP requests from in until it is closed, then releases the leases the agent still holds. Stopped by
// a signal instead (Claude Code ending the server with SIGTERM, Ctrl+C, a closed console on Windows), it releases
// them too and exits the process, so a slot does not sit idle until its lease lapses.
func Serve(cl client.Client, in io.Reader, out io.Writer) error {
	leases := &held{}
	cl.Leases = leases.list
	var once sync.Once
	release := func() {
		once.Do(func() {
			for _, id := range leases.list() {
				_, _ = cl.Call(server.Request{Op: server.OpRelease, Ref: id})
			}
		})
	}
	defer release()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer func() { signal.Stop(sigs); close(sigs) }() // no delivery after Stop: closing ends the goroutine
	go func() {
		if _, ok := <-sigs; ok {
			release()
			os.Exit(0)
		}
	}()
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
		// A UTF-8 byte order mark, which Windows tools (PowerShell pipes, some editors) put in front of text, would
		// make the first request (initialize) unparseable.
		line := bytes.TrimPrefix(sc.Bytes(), []byte("\xef\xbb\xbf"))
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
			res, rerr := handle(cl, leases, req)
			write(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr})
		}(req)
	}
	wg.Wait()
	return sc.Err()
}

func handle(cl client.Client, leases *held, req rpcRequest) (any, *rpcError) {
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
		args, err := checkArgs(p.Name, p.Arguments)
		if err != nil {
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": "error: " + err.Error()}}, "isError": true}, nil
		}
		text, err := call(cl, leases, p.Name, args)
		if err != nil {
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": "error: " + err.Error()}}, "isError": true}, nil
		}
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}, nil
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}

// argAliases are argument names a tool accepts besides its own, for ones agents use by analogy with other tools.
var argAliases = map[string]map[string]string{
	"daleq_wait": {"wait_sec": "max_seconds"},
}

// checkArgs refuses a call whose arguments the tool does not know or that lacks a required one, so a misspelled
// argument (timeout for timeout_sec, id for ref) is an error the agent sees instead of silently using a default.
func checkArgs(name string, raw json.RawMessage) (json.RawMessage, error) {
	var schema map[string]any
	for _, t := range tools() {
		if t := t.(map[string]any); t["name"] == name {
			schema = t["inputSchema"].(map[string]any)
		}
	}
	if schema == nil {
		return raw, nil // call reports the unknown tool
	}
	args := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, fmt.Errorf("bad arguments: %v", err)
		}
	}
	props := schema["properties"].(map[string]any)
	for alias, real := range argAliases[name] {
		if v, ok := args[alias]; ok {
			if _, both := args[real]; !both {
				args[real] = v
			}
			delete(args, alias)
		}
	}
	var unknown []string
	for k := range args {
		if _, ok := props[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		valid := make([]string, 0, len(props))
		for k := range props {
			valid = append(valid, k)
		}
		sort.Strings(unknown)
		sort.Strings(valid)
		return nil, fmt.Errorf("unknown argument %s for %s; valid arguments: %s", strings.Join(unknown, ", "), name, strings.Join(valid, ", "))
	}
	required, _ := schema["required"].([]string)
	for _, k := range required {
		if v, ok := args[k]; !ok || string(v) == `""` || string(v) == "null" {
			return nil, fmt.Errorf("%s is required", k)
		}
	}
	return json.Marshal(args)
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
				"task":      str("A task of the project's .daleq.toml (daleq_tasks lists them): runs its command with its settings, instead of cmd"),
				"task_args": str("With task: extra arguments appended to the task's command, e.g. \"-run TestFoo\""),
				"cmd": str("Shell command (sh -o pipefail -c; cmd /C on Windows). Runs with stdin closed and CI=true. " +
					"A pipeline fails when any command in it fails, so `go test ./... 2>&1 | tail -30` reports go test's failure. " +
					"No need to pipe through tail/head: the result has the last lines and daleq_logs reads the rest."),
				"ok_exit": map[string]any{"type": "array", "items": map[string]any{"type": "integer"},
					"description": "Exit codes besides 0 that mean success, e.g. [77] for a script's \"skipped\""},
				"pipefail":         boolean("Default true. false: a pipeline's status is its last command's (plain sh)"),
				"cwd":              str("Absolute working directory. Always pass it (your repository or worktree): the default is the directory the daleq MCP server started in, which may be another tree"),
				"kind":             map[string]any{"type": "string", "enum": []string{"cpu", "io"}, "description": "cpu: builds/tests (weighted pool); io: downloads, servers, polling"},
				"weight":           num("CPU budget units, e.g. 4 for a full build, 1 for lint (default 1)"),
				"priority":         num("Higher runs first (default 0); waiting jobs gain priority over time"),
				"key":              str("Idempotency key; default derived from cmd+cwd+env and the source tree. A key you choose applies within cwd: the same key in another directory is another job. \"-\" disables."),
				"force":            boolean("Run again even if the key matches a finished success"),
				"reuse_on":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Globs (relative to cwd, ** crosses directories) of the files the result depends on, e.g. [\"**/*.go\", \"go.mod\", \"go.sum\"]: a finished success is reused while they are unchanged, whatever else in the tree changed (default: the whole tree). A glob that matches no file: the whole tree again, and reuse_fallback says why. The result's reuse_on names the globs the key covered, also when a task set them"},
				"timeout_sec":      num("Wall-clock limit, also for a ready server (default 1800, max 21600; a larger value is lowered to the max). A server (ready_on or a ready probe) has no default: without timeout_sec it is asked about instead, see ready_on"),
				"idle_timeout_sec": num("Kill after this long without output (default 600, 0 = off; not applied once ready)"),
				"fail_on":          str("Regex on output that ends the job as failed (e.g. a fatal error line)"),
				"ready_on":         str("Regex on output that marks the job ready but keeps it running (e.g. \"listening on\"). Without timeout_sec a server runs until it is no longer needed: after an hour daleq resumes your session to ask (answer KEEP or STOP, or call daleq_keep), and stops it 15 minutes after an unanswered question"),
				"ready_http":       str("Ready probe: daleq GETs this URL while the job runs and marks it ready on a 2xx or 3xx answer, e.g. \"http://localhost:3000/health\". Only this machine (localhost, 127.0.0.1, ::1) unless the user's config.json allows the host (ready_hosts). Ready probes make the job a server like ready_on; with several ready_* the first to pass counts, and the result's ready_by names it"),
				"ready_tcp":        str("Ready probe: ready when HOST:PORT accepts a connection, e.g. \"localhost:5432\" (same host rule as ready_http)"),
				"ready_cmd":        str("Ready probe: a shell command run again and again (same shell, cwd and env as cmd; 10 s per try, output dropped) until it exits 0, e.g. \"pg_isready -q\". Bash deny rules apply to it"),
				"check_in_sec":     num("Ask whether the job is still needed every this many seconds of running; 0 = never (default 3600 for ready_on or a ready probe without timeout_sec, else never)"),
				"locks": map[string]any{"type": "array", "description": "Named locks held while running",
					"items": obj(map[string]any{"name": str("Lock name, e.g. repo/node_modules"),
						"mode":  map[string]any{"type": "string", "enum": []string{"exclusive", "shared"}},
						"scope": map[string]any{"type": "string", "enum": []string{"node", "cluster"}, "description": "node (default): per machine; cluster: across all machines (e.g. a deploy)"}}, "name")},
				"needs":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Capabilities the job needs on its machine, e.g. [\"go>=1.23\", \"docker\"]; daleq cluster status shows what each node has"},
				"os":        str("Run only on this OS (darwin, linux, windows)"),
				"node":      str("Run only on this node"),
				"tags":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Node tags the job needs (set in a node's config.json)"},
				"memory_mb": num("Memory the job needs; a node is not overbooked"),
				"shell":     map[string]any{"type": "string", "enum": []string{"sh", "bash", "cmd", "powershell", "pwsh"}, "description": "Shell for cmd (default sh, or cmd.exe on Windows); the job goes to a node that has it"},
				"here":      boolean("In a cluster: run on this machine only, with no snapshot of the source sent to another machine"),
				"keep_awake": boolean("Keep the machine from sleeping while this job is active. Default: on for builds and tests, " +
					"off for servers (ready_on or a ready probe) and io jobs without outputs; the machine's keep_awake: off wins"),
				"outputs": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Paths or globs (relative to cwd) to keep when the job succeeds, for later jobs (inputs) or daleq_fetch"},
				"after":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Job ids/keys this one runs after; it is cancelled if one of them fails. Submit a whole chain at once."},
				"inputs": map[string]any{"type": "array", "description": "Outputs of other jobs to unpack into the cwd before starting (implies after)",
					"items": obj(map[string]any{"job": str("Upstream job id or key"), "name": str("The output, as the upstream job declared it"),
						"as": str("Directory under cwd to unpack into (default .)")}, "job", "name")},
				"resources": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer", "minimum": 1},
					"description": "Slots of plugin resource pools to lease while running, e.g. {\"sim\": 1} (daleq pools lists them); plugin jobs usually fill this in themselves"},
				"env":      map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Extra environment variables, on top of the project's .daleq.toml"},
				"label":    str("Short label shown in listings"),
				"wait_sec": num("Wait up to this long (max 120) for the job to finish before returning"),
				"notify":   str("Shell command run when the job ends (DALEQ_ID, DALEQ_STATE, DALEQ_EXIT… in env), retried with backoff. \"claude\" resumes your session with a one-line report (needs session)."),
				"session":  str("Your Claude Code session id, for notify=\"claude\""),
				"plugin":   str("Run a plugin job type instead of cmd (cmd may then be empty), e.g. \"ios\""),
				"args":     map[string]any{"type": "object", "description": "Arguments of the plugin job"},
			}),
		},
		map[string]any{
			"name": "daleq_tasks",
			"description": "The project's named tasks from .daleq.toml (build, test, serve…) with their commands and settings. " +
				"Prefer running one (daleq_submit with task) over guessing the command.",
			"inputSchema": obj(map[string]any{"cwd": str("Absolute directory in the project (default: the project directory)")}),
		},
		map[string]any{
			"name":        "daleq_wait",
			"description": "Wait for a job to finish (or become ready), at most max_seconds (≤120, default 60). Returns its state; call again while it is queued or running.",
			"inputSchema": obj(map[string]any{"ref": refProp, "max_seconds": num("At most 120 (default 60)"),
				"until_ready": boolean("Also return when a job with ready_on or a ready probe becomes ready (ready_by says which check)")}, "ref"),
		},
		map[string]any{
			"name":        "daleq_status",
			"description": "A job's current state, timestamps (submitted/started/ready/finished, UTC), exit code, kill reason, and the last output lines once finished.",
			"inputSchema": obj(map[string]any{"ref": refProp}, "ref"),
		},
		map[string]any{
			"name": "daleq_logs",
			"description": "Read a job's output: tail_lines for the end, offset (+max_bytes) to read incrementally (pass next_offset back to continue), " +
				"or grep to get only the matching lines, each prefixed with its byte offset (read around one with offset, or pass context). " +
				"since/until keep any of these to the output written in a time window; the result's window says how it was read.",
			"inputSchema": obj(map[string]any{"ref": refProp, "offset": num("Byte offset to read (or grep) from"),
				"max_bytes": num("Default 16384, max 1048576"), "tail_lines": num("Return only the last N lines (each cut at 500 bytes, 8 KiB in all; offset reads full lines)"),
				"grep":           str("Regexp (RE2; (?i) for any case), e.g. \"FAIL|panic|error:\": return only matching lines"),
				"context":        num("With grep: also N lines before and after each match (max 100), as \"OFFSET- line\"; groups that touch are merged, \"--\" separates the others. Counts towards max_bytes"),
				"context_before": num("With grep: lines before each match only (default: context)"),
				"context_after":  num("With grep: lines after each match only (default: context)"),
				"since": str("Only output written at or after this time (to the second): \"2m\" = 2 minutes ago, \"+2m\" = 2 minutes after the job started, " +
					"\"12:03\" or \"12:03:05\" = that time of day while the job ran (the daemon's zone), or RFC 3339 (\"2026-11-19T12:03:00Z\"). " +
					"Jobs run by a daleq older than this option have no times: the call fails and says so"),
				"until": str("Only output written up to this time; same forms as since")}, "ref"),
		},
		map[string]any{
			"name":        "daleq_fetch",
			"description": "Unpack a finished job's kept outputs (declared with outputs) into a directory on this machine, wherever the job ran.",
			"inputSchema": obj(map[string]any{"ref": refProp, "name": str("One output (default: all)"),
				"dest": str("Absolute directory to unpack into (default: the project directory)")}, "ref"),
		},
		map[string]any{
			"name":        "daleq_keep",
			"description": "Say a running job is still needed (a server daleq asked about): it keeps running and is asked about again after its check-in interval.",
			"inputSchema": obj(map[string]any{"ref": refProp}, "ref"),
		},
		map[string]any{
			"name":        "daleq_cancel",
			"description": "Cancel a job by id or key: a queued job is dropped, a running one has its whole process tree stopped.",
			"inputSchema": obj(map[string]any{"ref": refProp}, "ref"),
		},
		map[string]any{
			"name": "daleq_lease",
			"description": "Take a slot of a resource pool (e.g. sim, ipad or watch simulators) for yourself, for hands-on device work such as screenshots " +
				"or driving a UI. Returns the lease id and the device id (slot_id; jobs see it as env_var). Every daleq call " +
				"you make renews the lease; pass renew to renew it without doing anything else. Quiet past ttl_sec, queued " +
				"jobs may reclaim it; quiet past lapse_sec or held past max_sec, it ends. daleq_release when done.",
			"inputSchema": obj(map[string]any{
				"pool":      str("Pool to lease from, e.g. sim (`daleq pools` lists them)"),
				"renew":     str("Instead of leasing: renew this lease id"),
				"note":      str("What you are doing with it, shown to others"),
				"ttl_sec":   num("Quiet this long and queued jobs may take it (default and cap: lease_ttl_sec, 120)"),
				"lapse_sec": num("Quiet this long and it ends (default and cap: lease_lapse_sec, 900)"),
				"max_sec":   num("It ends after this long in any case (default and cap: lease_max_sec, 7200)"),
				"wait_sec":  num("Wait up to this long (max 120) for a free slot"),
			}),
		},
		map[string]any{
			"name":        "daleq_release",
			"description": "End a lease from daleq_lease. The slot is reset (healed) before anyone uses it again.",
			"inputSchema": obj(map[string]any{"lease": str("Lease id")}, "lease"),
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
	ID             string                  `json:"id"`
	Key            string                  `json:"key,omitempty"`
	State          model.State             `json:"state"`
	Attached       bool                    `json:"attached,omitempty"`
	Position       *int                    `json:"queue_position,omitempty"`
	Waiting        string                  `json:"waiting,omitempty"` // queued: why it has not started
	Node           string                  `json:"node,omitempty"`
	ExitCode       *int                    `json:"exit_code,omitempty"`
	KillReason     string                  `json:"kill_reason,omitempty"`
	SubmittedAt    *time.Time              `json:"submitted_at,omitempty"` // only until it starts
	StartedAt      *time.Time              `json:"started_at,omitempty"`
	ReadyAt        *time.Time              `json:"ready_at,omitempty"`
	ReadyBy        string                  `json:"ready_by,omitempty"` // the check that made it ready: ready_on, ready_http, ready_tcp, ready_cmd
	FinishedAt     *time.Time              `json:"finished_at,omitempty"`
	DurationSec    *float64                `json:"duration_sec,omitempty"`
	LastOutputAt   *time.Time              `json:"last_output_at,omitempty"`
	LogSize        int64                   `json:"log_bytes"`
	LogDropped     int64                   `json:"log_dropped_bytes,omitempty"`
	Cmd            string                  `json:"cmd"`
	Cwd            string                  `json:"cwd,omitempty"`
	StopsAt        *time.Time              `json:"stops_at,omitempty"`     // ready: when timeout_sec stops it
	StillNeeded    string                  `json:"still_needed,omitempty"` // check-ins: the open question, or when the next one comes
	Tail           string                  `json:"tail,omitempty"`
	Phase          string                  `json:"phase,omitempty"`
	Progress       *model.Progress         `json:"progress,omitempty"` // real counts (tests done/total); total 0 = unknown
	Slots          []model.SlotRef         `json:"slots,omitempty"`
	Outputs        map[string]model.Output `json:"outputs,omitempty"`
	After          []string                `json:"after,omitempty"`
	Result         json.RawMessage         `json:"result,omitempty"`
	Task           string                  `json:"task,omitempty"`            // submit: the .daleq.toml task it ran
	ReadyCmd       string                  `json:"ready_cmd,omitempty"`       // submit of a task: the ready probe command it runs
	ProjectEnv     []string                `json:"project_env,omitempty"`     // submit: variables set from .daleq.toml (names only)
	ProjectNeeds   []string                `json:"project_needs,omitempty"`   // submit: tool requirements added from .daleq.toml
	ProjectIgnored []string                `json:"project_ignored,omitempty"` // submit: .daleq.toml keys this daleq does not know, skipped
	Previous       string                  `json:"previous,omitempty"`        // submit ran it again: the last run of the same key, and why it was not reused
	Highlights     []string                `json:"highlights,omitempty"`      // failed: the first failure lines above the tail, "OFFSET: line"
	Warning        string                  `json:"warning,omitempty"`         // succeeded, yet the tail reads like a failure
	Adjusted       []string                `json:"adjusted,omitempty"`        // submit: arguments the daemon changed (a cap)
	Next           string                  `json:"next,omitempty"`

	// submit: those of project_env that replace a variable the submitter had, which the job would have inherited
	ProjectEnvOverrides []string `json:"project_env_overrides,omitempty"`

	// submit: the key covered only the files matching these globs, or why it covered the whole tree after all
	ReuseOn       []string `json:"reuse_on,omitempty"`
	ReuseFallback string   `json:"reuse_fallback,omitempty"`
}

// FailureLine matches the lines test runners and compilers print when something failed. A succeeded job whose tail
// has one probably hid a failure (`cmd; echo done`, `|| true`, a pipe with pipefail off).
var FailureLine = regexp.MustCompile(`(?m)^(FAIL\b|--- FAIL|panic: |npm ERR!|error(\[E\d+\])?: |fatal: |Traceback \(most recent call last\))`)

func ptr[T any](v T) *T { return &v }

// sec rounds a time to whole seconds: agents don't need the microseconds, and they cost tokens.
func sec(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	r := t.UTC().Round(time.Second)
	return &r
}

func summarize(v model.View) summary {
	s := summary{ID: v.ID, Key: v.Key, State: v.State, Attached: v.Attached, Position: v.Position, ExitCode: v.ExitCode,
		KillReason: v.KillReason, StartedAt: sec(v.StartedAt), ReadyAt: sec(v.ReadyAt), ReadyBy: v.ReadyBy,
		FinishedAt: sec(v.FinishedAt), LastOutputAt: sec(v.LastOutputAt), LogSize: v.LogSize, LogDropped: v.LogDropped, Cmd: v.Request.Cmd, Cwd: v.Request.Cwd, Tail: v.Tail,
		Phase: v.Phase, Progress: v.Progress, Slots: v.Slots, Result: v.Result, Waiting: v.Waiting, Node: v.Node,
		Outputs: v.Outputs, After: v.Request.After}
	if v.StartedAt == nil {
		s.SubmittedAt = sec(&v.SubmittedAt)
	}
	if v.State.Active() && v.State != model.Queued {
		s.StillNeeded = model.CheckInNote(v.Job)
	}
	if v.DurationSec != nil {
		d := float64(int(*v.DurationSec*10)) / 10
		s.DurationSec = &d
	}
	switch v.State {
	case model.Queued, model.Running:
		s.Next = fmt.Sprintf("still %s: call daleq_wait {\"ref\":%q} again (or daleq_logs to peek)", v.State, v.ID)
	case model.Ready:
		s.Next = "ready and still running; daleq_cancel when done with it"
		if v.StartedAt != nil && v.Request.TimeoutSec > 0 {
			s.StopsAt = sec(ptr(v.StartedAt.Add(time.Duration(v.Request.TimeoutSec) * time.Second)))
			s.Next += fmt.Sprintf("; timeout_sec (%d) stops it at stops_at: submit with a larger timeout_sec (max 21600) to keep a server longer", v.Request.TimeoutSec)
		}
	case model.Succeeded:
		if l := FailureLine.FindString(v.Tail); l != "" {
			s.Warning = fmt.Sprintf("exit 0, but the output has a %q line: a failure may be hidden (cmd; other, || true, or pipefail off)", strings.TrimSpace(l))
		}
	case model.Failed:
		s.Next = "see highlights (first failure lines, \"OFFSET: line\") and tail; daleq_logs {\"offset\": OFFSET} reads around one, grep finds more"
		if v.LogSize == 0 {
			s.Next = "failed with no output at all: check that the command exists and cwd is right"
		}
		if v.ExitCode != nil && *v.ExitCode == 141 && strings.Contains(v.Request.Cmd, "|") {
			s.Next = "exit 141 is SIGPIPE: a command in the pipeline was cut off by a reader that quit early (| head, | grep -q), " +
				"which fails the job under pipefail. Drop the pipe (the result has the tail), or pipefail=false"
		}
	default:
		s.Next = "see tail / kill_reason; daleq_logs with grep (e.g. \"FAIL|panic|error\") finds errors further up"
	}
	if v.Attached {
		// The command did not run now: say so, so a stale result is never mistaken for a fresh one.
		if v.FinishedAt != nil {
			on := "in the same tree"
			if g := v.Request.ReuseOn; len(g) > 0 && v.Request.ReuseFallback == "" {
				on = "with the same files matching " + strings.Join(g, ", ") + " (reuse_on: no other file was compared)"
			}
			s.Next = strings.TrimPrefix(s.Next+"; ", "; ") + fmt.Sprintf("this is an earlier run of the same command %s, finished %s ago; force=true runs it again",
				on, time.Since(*v.FinishedAt).Round(time.Second))
		} else {
			s.Next = "the same command was already " + string(v.State) + "; attached to it. " + s.Next
		}
		if v.SourceChanged {
			s.Next = fmt.Sprintf("attached to a run started before your changes, so it does not test them: daleq_cancel {\"ref\":%q} and submit again to test them. ", v.ID) + s.Next
		}
	}
	return s
}

// asText renders a tool result. No HTML escaping: commands and output are full of &&, <, > and ->, which
// would otherwise reach the agent as \u0026\u0026 and \u003c.
func asText(v any) (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	err := enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n"), err
}

// runningTail is how many output lines wait and status show for a job that is still running.
const runningTail = 5

// jobText renders one job for wait/status/submit/cancel. A running job gets its last few output lines as tail,
// so an agent can see how far it got without a daleq_logs call.
func jobText(cl client.Client, v model.View) (string, error) { return jobTextWith(cl, v, nil) }

func jobTextWith(cl client.Client, v model.View, extra func(*summary)) (string, error) {
	s := summarize(v)
	if extra != nil {
		extra(&s)
	}
	if v.State.Active() && v.State != model.Queued && s.Tail == "" && v.LogSize > 0 {
		if res, err := cl.Call(server.Request{Op: server.OpLogs, Ref: v.ID, TailLines: runningTail}); err == nil && res.Logs != nil {
			s.Tail = strings.TrimRight(res.Logs.Text, "\n")
		}
	}
	if v.State.Terminal() && v.State != model.Succeeded && v.State != model.Cancelled {
		s.Highlights = highlights(cl, v)
	}
	return asText(s)
}

// previousRun names the latest earlier job with the same key as v, which submit just started, and why submit did not
// attach to it, so an agent can tell a rerun from a first run: "ID (succeeded 4m ago; the source changed since)".
func previousRun(cl client.Client, v model.View, force bool) string {
	if v.Key == "" || v.Key == "-" {
		return ""
	}
	res, err := cl.Call(server.Request{Op: server.OpList, All: true})
	if err != nil {
		return ""
	}
	var prev *model.View
	for i := range res.Jobs {
		j := &res.Jobs[i]
		if j.Key == v.Key && j.ID != v.ID && j.Seq < v.Seq && (prev == nil || j.Seq > prev.Seq) {
			prev = j
		}
	}
	if prev == nil {
		return ""
	}
	when := string(prev.State)
	if prev.FinishedAt != nil {
		when += " " + time.Since(*prev.FinishedAt).Round(time.Second).String() + " ago"
	}
	var why string
	switch {
	case prev.State == model.Cancelled || prev.CancelRequested:
		why = "it was cancelled"
	case prev.State != model.Succeeded:
		why = "only successes are reused"
	case force:
		why = "force"
	case !server.FinishedRunReusable(v.Request):
		why = "a finished server (ready_on or a ready probe) or io job without outputs is never reused: it ran again"
	case v.Fingerprint == "":
		why = "cwd is not a git tree, so its source can't be compared"
	case prev.Fingerprint != v.Fingerprint:
		why = "the source changed since"
	case v.ToolsChanged != "":
		why = "tools changed since: " + v.ToolsChanged
	default:
		why = "it is older than reuse_hours"
	}
	return prev.ID + " (" + when + "; " + why + ")"
}

// highlightLines are the lines test runners, compilers and package managers print where something went wrong.
const highlightLines = `--- FAIL|^FAIL\b|panic: |fatal error: |WARNING: DATA RACE|^\s*(error|Error|ERROR)(\[\w+\])?: |npm ERR!|` +
	`_test\.go:\d+: |^Traceback \(most recent call last\)|^\s*\w*(Error|Exception): |\): error TS\d+: |:\d+(:\d+)?: (fatal )?error(\[\w+\])?: `

// locationLines are "file.ext:LINE:COL: message" lines. Compilers print their errors so (Go's without the word
// "error"), but also their warnings and notes, which can be many: they fill highlights only after highlightLines, and
// without the warnings and notes.
const locationLines = `^\S+\.\w+:\d+:\d+: `

// notFailure matches compiler diagnostics that are not errors.
var notFailure = regexp.MustCompile(`^\S+:\d+(:\d+)?: (warning|note|remark|info)(\[[^\]]*\])?: `)

// maxHighlights caps the failure lines a failed job's result shows.
const maxHighlights = 10

// highlights finds the first failure lines of a finished job that lie above its tail, so an agent sees the first
// error (a --- FAIL or DATA RACE far above the end of a stack trace) without paging through daleq_logs. The daemon
// scans the whole output, the kept head and tail of a capped log included. Error lines are picked first, compiler
// locations after them; the result is in output order.
func highlights(cl client.Client, v model.View) []string {
	if v.LogSize == 0 || v.LogSize <= int64(len(v.Tail))+1 {
		return nil // the tail is the whole output
	}
	inTail := map[string]bool{} // shown already (the tail is what a terminal shows, so compare text, not offsets)
	for _, l := range strings.Split(v.Tail, "\n") {
		inTail[l] = true
	}
	type hit struct {
		off  int64
		text string
	}
	var picked []hit
	seen := map[int64]bool{}
	for _, q := range []struct {
		re  string
		max int64
	}{{highlightLines, 4096}, {locationLines, 16384}} {
		if len(picked) == maxHighlights {
			break
		}
		res, err := cl.Call(server.Request{Op: server.OpLogs, Ref: v.ID, Grep: q.re, MaxBytes: q.max})
		if err != nil || res.Grep == nil {
			return nil // an older daemon has no grep: the tail still says what it can
		}
		for _, l := range strings.Split(strings.TrimSuffix(res.Grep.Text, "\n"), "\n") {
			off, line, ok := strings.Cut(l, ": ")
			n, err := strconv.ParseInt(off, 10, 64)
			if !ok || err != nil || inTail[line] || seen[n] || notFailure.MatchString(line) {
				continue
			}
			seen[n] = true
			if picked = append(picked, hit{n, l}); len(picked) == maxHighlights {
				break
			}
		}
	}
	sort.Slice(picked, func(i, j int) bool { return picked[i].off < picked[j].off })
	out := make([]string, 0, len(picked))
	for _, h := range picked {
		out = append(out, h.text)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func call(cl client.Client, leases *held, name string, raw json.RawMessage) (string, error) {
	var a struct {
		model.Request
		Ref        string `json:"ref"`
		Dest       string `json:"dest"`
		FetchName  string `json:"name"`
		WaitSec    int    `json:"wait_sec"`
		MaxSeconds int    `json:"max_seconds"`
		UntilReady bool   `json:"until_ready"`
		Offset     int64  `json:"offset"`
		MaxBytes   int64  `json:"max_bytes"`
		TailLines  int    `json:"tail_lines"`
		Grep       string `json:"grep"`
		Since      string `json:"since"`
		Until      string `json:"until"`
		Context    int    `json:"context"`
		CtxBefore  *int   `json:"context_before"`
		CtxAfter   *int   `json:"context_after"`
		Pipefail   *bool  `json:"pipefail"`
		All        bool   `json:"all"`
		Limit      int    `json:"limit"`
		server.LeaseRequest
		Renew    string `json:"renew"`
		LeaseRef string `json:"lease"`
		TaskArgs string `json:"task_args"`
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
		if a.Pipefail != nil && !*a.Pipefail {
			env := map[string]string{"DALEQ_PIPEFAIL": "0"}
			for k, v := range r.Env {
				env[k] = v
			}
			r.Env = env
		}
		switch {
		case r.Task != "" && r.Cmd != "":
			return "", fmt.Errorf("pass either task or cmd (extra arguments for a task go in task_args)")
		case r.Task != "":
			r.Cmd = a.TaskArgs // project.Apply appends it to the task's command
		case a.TaskArgs != "":
			return "", fmt.Errorf("task_args needs task")
		case r.Cmd == "" && r.Plugin == "":
			return "", fmt.Errorf("cmd or task is required")
		}
		applied, err := project.Apply(&r)
		if err != nil {
			return "", err // don't run without the environment the project asked for
		}
		if r.Shell == "" && r.OS == "" && r.Node == "" && r.Plugin == "" {
			r.ShellFamily = proc.SyntaxFamily(r.Cmd) // see model.Request.ShellFamily
			if r.ShellFamily == "" {
				r.ShellFamily = proc.SyntaxFamily(r.ReadyCmd) // the ready probe's command runs under the same shell
			}
		}
		if r.Session == "" {
			r.Session = client.SessionID()
		}
		res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &r})
		if err != nil {
			return "", err
		}
		v := *res.Job
		if a.WaitSec > 0 && !v.State.Terminal() {
			w, err := cl.Call(server.Request{Op: server.OpWait, Ref: v.ID, MaxWaitSec: bounded(a.WaitSec, 0), UntilReady: r.HasReadyCheck()})
			if err != nil {
				return "", err
			}
			attached, changed := v.Attached, v.SourceChanged
			v = *w.Job
			v.Attached, v.SourceChanged = attached, changed
		}
		return jobTextWith(cl, v, func(s *summary) {
			s.ProjectEnv = applied.Env
			s.ProjectNeeds = applied.Needs
			s.ProjectIgnored = applied.Ignored
			s.Task = applied.Task
			if applied.Task != "" {
				s.ReadyCmd = r.ReadyCmd
			}
			if !v.Attached && a.TimeoutSec > 0 && v.Request.TimeoutSec != a.TimeoutSec {
				s.Adjusted = append(s.Adjusted, fmt.Sprintf("timeout_sec %d is over the daemon's cap: the job runs with %d", a.TimeoutSec, v.Request.TimeoutSec))
			}
			s.ProjectEnvOverrides = applied.Overrides
			if s.ReuseFallback = v.Request.ReuseFallback; s.ReuseFallback == "" {
				s.ReuseOn = v.Request.ReuseOn
			}
			if !v.Attached {
				s.Previous = previousRun(cl, v, r.Force)
			}
		})
	case "daleq_tasks":
		dir := a.Cwd
		if dir == "" {
			dir, _ = os.Getwd()
		}
		tasks, err := project.Tasks(dir)
		if err != nil {
			return "", err
		}
		if len(tasks) == 0 {
			return "no tasks in " + project.File + " here: submit commands with cmd", nil
		}
		out, _ := json.MarshalIndent(tasks, "", " ")
		return string(out), nil
	case "daleq_wait":
		res, err := cl.Call(server.Request{Op: server.OpWait, Ref: a.Ref, MaxWaitSec: bounded(a.MaxSeconds, 60), UntilReady: a.UntilReady})
		if err != nil {
			return "", err
		}
		return jobText(cl, *res.Job)
	case "daleq_status":
		res, err := cl.Call(server.Request{Op: server.OpStatus, Ref: a.Ref})
		if err != nil {
			return "", err
		}
		return jobText(cl, *res.Job)
	case "daleq_fetch":
		dest := a.Dest
		if dest == "" {
			dest, _ = os.Getwd()
		}
		got, err := cl.Fetch(a.Ref, a.FetchName, dest)
		if err != nil {
			return "", err
		}
		out, _ := json.MarshalIndent(got, "", " ")
		return string(out), nil
	case "daleq_keep":
		res, err := cl.Call(server.Request{Op: server.OpKeep, Ref: a.Ref})
		if err != nil {
			return "", err
		}
		return jobText(cl, *res.Job)
	case "daleq_cancel":
		res, err := cl.Call(server.Request{Op: server.OpCancel, Ref: a.Ref})
		if err != nil {
			return "", err
		}
		v := *res.Job
		if !v.State.Terminal() { // answer once the process tree is gone (SIGTERM grace is 5 s), not on the signal
			if w, err := cl.Call(server.Request{Op: server.OpWait, Ref: v.ID, MaxWaitSec: 15}); err == nil && w.Job != nil {
				v = *w.Job
			}
		}
		return jobText(cl, v)
	case "daleq_logs":
		if a.MaxBytes <= 0 {
			a.MaxBytes = 16 * 1024
		}
		req := server.Request{Op: server.OpLogs, Ref: a.Ref, Offset: a.Offset, MaxBytes: a.MaxBytes, TailLines: a.TailLines, Grep: a.Grep,
			Since: a.Since, Until: a.Until, CtxBefore: a.Context, CtxAfter: a.Context}
		if a.CtxBefore != nil {
			req.CtxBefore = *a.CtxBefore
		}
		if a.CtxAfter != nil {
			req.CtxAfter = *a.CtxAfter
		}
		res, err := cl.Call(req)
		if err != nil {
			return "", err
		}
		windowed := a.Since != "" || a.Until != ""
		older := fmt.Errorf("the daemon is older than since/until and context: restart it (daleq doctor says how)")
		if a.Grep != "" {
			if res.Grep == nil {
				return "", fmt.Errorf("the daemon is older than grep: restart it (daleq doctor says how)")
			}
			if (windowed && res.Grep.Window == nil) || (req.CtxBefore+req.CtxAfter > 0 && res.Grep.Before+res.Grep.After == 0) {
				return "", older
			}
			return asText(res.Grep)
		}
		if windowed && res.Logs.Window == nil {
			return "", older
		}
		return asText(res.Logs)
	case "daleq_lease":
		if a.Renew != "" {
			res, err := cl.Call(server.Request{Op: server.OpRenew, Leases: []string{a.Renew}})
			if err != nil {
				leases.drop(a.Renew)
				return "", err
			}
			return asText(res.Leases[0])
		}
		r := a.LeaseRequest
		if r.Pool == "" {
			return "", fmt.Errorf("pool is required (or renew)")
		}
		if r.Holder == "" {
			r.Holder = client.SessionID()
		}
		res, err := cl.Call(server.Request{Op: server.OpLease, LeaseReq: &r, MaxWaitSec: float64(min(max(a.WaitSec, 0), 120))})
		if err != nil {
			return "", err
		}
		leases.add(res.Lease.ID)
		return asText(struct {
			server.Lease
			Next string `json:"next"`
		}{*res.Lease, fmt.Sprintf("drive device %s directly; daleq_release {\"lease\":%q} when done", res.Lease.SlotID, res.Lease.ID)})
	case "daleq_release":
		res, err := cl.Call(server.Request{Op: server.OpRelease, Ref: a.LeaseRef})
		leases.drop(a.LeaseRef)
		if err != nil {
			return "", err
		}
		return asText(res.Lease)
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
