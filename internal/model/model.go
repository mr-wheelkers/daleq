// Package model holds the job types shared by the daemon, the supervisor, the CLI and the MCP shim.
package model

import (
	"encoding/json"
	"fmt"
	"time"
)

// SchemaVersion is bumped on any incompatible change to the request, job or protocol JSON.
const SchemaVersion = 1

// State of a job. Terminal states never change again.
type State string

const (
	Queued     State = "queued"
	Running    State = "running"
	Ready      State = "ready" // ready_on matched or a ready probe passed: still running, but usable (e.g. a server listening)
	Succeeded  State = "succeeded"
	Failed     State = "failed"
	TimedOut   State = "timed_out"
	IdleKilled State = "idle_killed"
	Cancelled  State = "cancelled"
	Orphaned   State = "orphaned" // its supervisor vanished without recording an outcome
)

// Terminal reports whether s is a final state.
func (s State) Terminal() bool {
	switch s {
	case Succeeded, Failed, TimedOut, IdleKilled, Cancelled, Orphaned:
		return true
	}
	return false
}

// Active reports whether a job in s still occupies (or waits for) resources.
func (s State) Active() bool { return s == Queued || s == Running || s == Ready }

// ExitCode is the CLI exit code for a finished job: 0 ok, 1 failed, 3 timeout, 4 infra, 5 cancelled.
// StillRunning (6) is returned when a bounded wait ran out first.
func (s State) ExitCode() int {
	switch s {
	case Succeeded:
		return 0
	case Failed:
		return 1
	case TimedOut, IdleKilled:
		return 3
	case Cancelled:
		return 5
	case Queued, Running, Ready:
		return StillRunning
	}
	return 4
}

// StillRunning is the exit code of a wait that handed back before the job finished.
const StillRunning = 6

// Kind says which pool a job runs in, as in .NET: CPU-bound work vs. waiting (downloads, servers, polling).
type Kind string

const (
	CPU Kind = "cpu"
	IO  Kind = "io"
)

// LockMode of a named lock: many shared holders, or one exclusive holder.
type LockMode string

const (
	Exclusive LockMode = "exclusive"
	Shared    LockMode = "shared"
)

// Lock is a named resource a job holds while it runs, e.g. "repo-x/node_modules".
type Lock struct {
	Name  string   `json:"name"`
	Mode  LockMode `json:"mode,omitempty"`  // default exclusive
	Scope string   `json:"scope,omitempty"` // "node" (default: one machine, e.g. its node_modules) or "cluster"
}

// Lock scopes.
const (
	ScopeNode    = "node"
	ScopeCluster = "cluster"
)

// Request is what a client submits.
type Request struct {
	Schema   int               `json:"schema,omitempty"`
	Cmd      string            `json:"cmd"`              // run by the shell (sh -c / cmd /C)
	Cwd      string            `json:"cwd,omitempty"`    // default: the client's directory
	Env      map[string]string `json:"env,omitempty"`    // added to the daemon's environment
	Kind     Kind              `json:"kind,omitempty"`   // default cpu
	Weight   int               `json:"weight,omitempty"` // CPU budget units (default 1); ignored for io
	Priority int               `json:"priority,omitempty"`
	Label    string            `json:"label,omitempty"`
	Task     string            `json:"task,omitempty"`    // a task of the project's .daleq.toml (the client expands it into Cmd)
	Session  string            `json:"session,omitempty"` // the submitting agent's session, for display and callbacks
	Path     string            `json:"path,omitempty"`    // the client's PATH, so jobs find the same tools (not part of the key)
	Origin   string            `json:"origin,omitempty"`  // the node the job was submitted from (set by the coordinator, not the client)
	// Prepared says the submitting machine already checked the cwd, ran the plugin's Prepare and took the source
	// fingerprint (SourceFingerprint): the coordinator may be another machine where none of that is visible.
	Prepared          bool   `json:"prepared,omitempty"`
	SourceFingerprint string `json:"source_fingerprint,omitempty"`
	// OriginHost is the submitting machine's hostname: without a snapshot, a job runs only where its files are.
	OriginHost string `json:"origin_host,omitempty"`
	OriginOS   string `json:"origin_os,omitempty"` // and its OS (WSL and its Windows host share a hostname)

	// Snapshot of the job's source, so it can run on a machine that does not have its files; Here pins it to the
	// submitting machine instead.
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	Here     bool      `json:"here,omitempty"`
	// KeepAwake: true holds the machine awake while this job is active, false never; nil = the default (jobs whose
	// result outlives them: not servers, not io jobs without outputs).
	KeepAwake *bool `json:"keep_awake,omitempty"`

	// Pipelines: Outputs are paths (or globs) relative to the cwd kept when the job succeeds; Inputs are other
	// jobs' outputs unpacked into the cwd before it starts; After holds it until those jobs succeed (a failed
	// one cancels it). Inputs imply After.
	Outputs []string `json:"outputs,omitempty"`
	Inputs  []Input  `json:"inputs,omitempty"`
	After   []string `json:"after,omitempty"`

	// Placement (PLAN phase 4). Plugins add their own in Prepare (iOS: darwin + ios-sim).
	OS   string   `json:"os,omitempty"`   // e.g. darwin, linux, windows
	Arch string   `json:"arch,omitempty"` // e.g. arm64, amd64
	Tags []string `json:"tags,omitempty"` // node tags it needs (from the node's config)
	Node string   `json:"node,omitempty"` // run only on this node
	// IfNodeUp fails the job at once when every node that could run it is not reporting, instead of waiting.
	IfNodeUp bool     `json:"if_node_up,omitempty"`
	Needs    []string `json:"needs,omitempty"`     // capabilities, e.g. "go>=1.23", "xcode"
	MemoryMB int      `json:"memory_mb,omitempty"` // memory it needs; nodes are not overbooked
	Shell    string   `json:"shell,omitempty"`     // "" (sh, cmd.exe on Windows), sh, bash, cmd, powershell, pwsh
	// ShellFamily ("sh" or "cmd") is set when Shell is "" and the command uses shell syntax: the family of the
	// submitter's default shell it was written for. Placement keeps the job off nodes whose default shell is the
	// other family (a sh command on cmd.exe, or the reverse).
	ShellFamily string `json:"shell_family,omitempty"`

	// Key makes submits idempotent: resubmitting an active or successfully finished job with the same key (and an
	// unchanged source tree) attaches to it instead of running again. Empty = derived from cmd + cwd + env + the
	// cwd's source fingerprint. "-" = never deduplicate.
	Key   string `json:"key,omitempty"`
	Force bool   `json:"force,omitempty"` // run even if the key matches a finished success
	// ReuseOn narrows the source fingerprint to the files matching these globs (relative to the cwd, ** crosses
	// directories), so an edit elsewhere does not run the job again. Whoever takes the fingerprint sets
	// ReuseFallback when the globs could not be used: why the key covers the whole tree after all.
	ReuseOn       []string `json:"reuse_on,omitempty"`
	ReuseFallback string   `json:"reuse_fallback,omitempty"`

	TimeoutSec     int    `json:"timeout_sec,omitempty"`      // wall clock; default 1800, capped by the daemon
	IdleTimeoutSec *int   `json:"idle_timeout_sec,omitempty"` // no output for this long = hung; default 600, 0 = off
	FailOn         string `json:"fail_on,omitempty"`          // regex on output: end the job early as failed
	ReadyOn        string `json:"ready_on,omitempty"`         // regex on output: mark ready, keep running
	// Ready probes, polled while the job runs; the first of these or ReadyOn to pass marks it ready (see ready.go).
	ReadyHTTP string `json:"ready_http,omitempty"` // GET this URL: ready on a 2xx or 3xx answer
	ReadyTCP  string `json:"ready_tcp,omitempty"`  // connect to HOST:PORT
	ReadyCmd  string `json:"ready_cmd,omitempty"`  // run by the job's shell in its cwd: ready on exit 0
	// CheckInSec: after running this long, daleq asks the submitting session whether the job is still needed, and
	// stops it if nobody keeps it (daleq keep) within CheckInGraceSec. 0 = never ask. Unset: a server (HasReadyCheck)
	// submitted without a timeout asks every DefaultCheckInSec and runs up to the daemon's max timeout.
	CheckInSec *int   `json:"check_in_sec,omitempty"`
	OkExit     []int  `json:"ok_exit,omitempty"` // exit codes besides 0 that mean success (e.g. 77 = skipped)
	Locks      []Lock `json:"locks,omitempty"`

	// Notify is a shell command the daemon runs when the job ends, with DALEQ_ID, DALEQ_STATE, DALEQ_EXIT,
	// DALEQ_KILL_REASON, DALEQ_LABEL, DALEQ_CMD, DALEQ_LOG and DALEQ_SESSION set (DALEQ_LOG is output.log, which
	// holds only the head once the output hit the log cap). A failing notify is retried with backoff
	// (rate-limited agents). "claude" is a preset: resume the submitting session headlessly.
	Notify string `json:"notify,omitempty"`

	// Plugin jobs: run a plugin's job type with these arguments instead of Cmd. Resources are slots of the
	// plugins' pools the job needs, e.g. {"sim": 1}; the plugin's Prepare usually fills them in.
	Plugin    string          `json:"plugin,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
	Resources map[string]int  `json:"resources,omitempty"`
	HealSlot  *SlotRef        `json:"heal_slot,omitempty"`  // internal: this job heals a dirty slot
	HealMode  string          `json:"heal_mode,omitempty"`  // internal: "" repair, "warm" bring up, "park" shut down
	NotBefore *time.Time      `json:"not_before,omitempty"` // internal: not started before this (heal retry backoff)
}

// SlotRef names one slot of a resource pool.
type SlotRef struct {
	Pool  string `json:"pool"`
	Index int    `json:"index"`
}

func (s SlotRef) String() string { return fmt.Sprintf("%s/%d", s.Pool, s.Index) }

// Defaults the daemon applies to a request before queueing it.
const (
	DefaultCheckInSec     = 3600 // a server without a timeout is asked about every hour
	CheckInGraceSec       = 900  // and stopped 15 minutes after an unanswered question
	DefaultTimeoutSec     = 1800
	DefaultIdleTimeoutSec = 600
	MaxTimeoutSec         = 6 * 3600
)

// Event is one line of a job's history.
type Event struct {
	At   time.Time `json:"at"`
	What string    `json:"what"`
}

// Job is a request plus everything that happened to it.
type Job struct {
	Schema      int    `json:"schema"`
	ID          string `json:"id"`
	Seq         int64  `json:"seq"`
	Key         string `json:"key"`
	Fingerprint string `json:"fingerprint,omitempty"`
	// Tools are the versions of the tools the job needs (Request.Needs) on the node it ran on. A finished success is
	// reused only while that node still has the same versions.
	Tools map[string]string `json:"tools,omitempty"`
	// ToolsChanged says why an earlier success of the same key was not reused: "go 1.23.1 → 1.23.2".
	ToolsChanged    string     `json:"tools_changed,omitempty"`
	Request         Request    `json:"request"`
	State           State      `json:"state"`
	SubmittedAt     time.Time  `json:"submitted_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	ReadyAt         *time.Time `json:"ready_at,omitempty"`
	ReadyBy         string     `json:"ready_by,omitempty"` // the check that made it ready: ready_on, ready_http, ready_tcp, ready_cmd
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	ExitCode        *int       `json:"exit_code,omitempty"`
	KillReason      string     `json:"kill_reason,omitempty"`
	SupervisorPID   int        `json:"supervisor_pid,omitempty"`
	CancelRequested bool       `json:"cancel_requested,omitempty"`
	// LeaseLapsed: the coordinator orphaned the job because its node stopped reporting, not because the job was
	// seen to die. Such a job is taken back when the node returns and still runs it.
	LeaseLapsed bool `json:"lease_lapsed,omitempty"`
	// PeakMemoryMB is the most memory the job held at once (see Status). MemoryHeldMB is what the scheduler set
	// aside for it when it started: what it asked for, what its kind of job took before, or a guess.
	PeakMemoryMB int               `json:"peak_memory_mb,omitempty"`
	MemoryHeldMB int               `json:"memory_held_mb,omitempty"`
	Node         string            `json:"node,omitempty"` // the node it was started on
	Notify       *NotifyState      `json:"notify,omitempty"`
	CheckIn      *CheckInState     `json:"check_in,omitempty"`
	Slots        []SlotRef         `json:"slots,omitempty"`   // leased while running
	Result       json.RawMessage   `json:"result,omitempty"`  // a plugin job's result
	Outputs      map[string]Output `json:"outputs,omitempty"` // declared outputs, kept as blobs
	Events       []Event           `json:"events"`
}

// AddEvent appends a timestamped history line.
func (j *Job) AddEvent(at time.Time, format string, args ...any) {
	j.Events = append(j.Events, Event{At: at.UTC(), What: fmt.Sprintf(format, args...)})
}

// Status is what the supervisor records in the job directory; the daemon folds it into the job.
type Status struct {
	SupervisorPID  int        `json:"supervisor_pid"`
	ChildPID       int        `json:"child_pid,omitempty"`
	ChildStartedAt *time.Time `json:"child_started_at,omitempty"`
	StartedAt      time.Time  `json:"started_at"`
	ReadyAt        *time.Time `json:"ready_at,omitempty"`
	ReadyBy        string     `json:"ready_by,omitempty"` // the check that made it ready (see Job.ReadyBy)
	LastOutputAt   *time.Time `json:"last_output_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	ExitCode       *int       `json:"exit_code,omitempty"`
	State          State      `json:"state"`              // running, ready, or a terminal state
	Phase          string     `json:"phase,omitempty"`    // plugin jobs: what they are doing now
	Progress       *Progress  `json:"progress,omitempty"` // plugin jobs: counted work in the current phase
	KillReason     string     `json:"kill_reason,omitempty"`
	Error          string     `json:"error,omitempty"` // could not start the command
	// PeakMemoryMB is the most memory the command and everything it started held at once, in MiB, as far as the
	// supervisor saw (0 = not measured).
	PeakMemoryMB int `json:"peak_memory_mb,omitempty"`
}

// Progress is a real count of work a running job has done, e.g. tests 37/120 or targets 3/5. It is only ever
// reported from things that were actually counted, never estimated: a percentage would sit at 99% for minutes.
type Progress struct {
	Label string `json:"label"`           // what is counted: "tests", "targets"
	Done  int    `json:"done"`            // finished so far
	Total int    `json:"total,omitempty"` // 0 = not known (yet)
}

// String is "tests 37/120", or "tests 37" while the total is unknown.
func (p Progress) String() string {
	if p.Total > 0 {
		return fmt.Sprintf("%s %d/%d", p.Label, p.Done, p.Total)
	}
	return fmt.Sprintf("%s %d", p.Label, p.Done)
}

// View is a job as clients see it: the job plus live, derived fields.
type View struct {
	Job
	Position     *int       `json:"position,omitempty"` // in the queue, 0 = next
	LogSize      int64      `json:"log_size"`
	LogDropped   int64      `json:"log_dropped,omitempty"` // bytes cut out of the middle by the log cap
	LastOutputAt *time.Time `json:"last_output_at,omitempty"`
	Phase        string     `json:"phase,omitempty"`
	Progress     *Progress  `json:"progress,omitempty"` // counted work, while running and only if the job reports it
	DurationSec  *float64   `json:"duration_sec,omitempty"`
	Tail         string     `json:"tail,omitempty"`     // last lines of output, on finished jobs
	Attached     bool       `json:"attached,omitempty"` // submit matched an existing job by key
	// SourceChanged: submit attached to an active job that started from another source tree than the caller's.
	SourceChanged bool   `json:"source_changed,omitempty"`
	Waiting       string `json:"waiting,omitempty"` // queued: why it has not started yet
	// Handed is the state a wait call last returned to its caller (ready, or the final one): whoever waited has
	// that news already, so `daleq watch` does not report it again. Kept in memory: empty after a daemon restart.
	Handed State `json:"handed,omitempty"`
}

// NotifyState tracks the completion callback of a finished job.
// CheckInState is where a job's check-ins stand (Request.CheckInSec).
type CheckInState struct {
	KeptAt  *time.Time `json:"kept_at,omitempty"`  // last confirmed still needed; the next ask is CheckInSec after it
	AskedAt *time.Time `json:"asked_at,omitempty"` // asked and not answered yet; stopped CheckInGraceSec after it
	StopAt  *time.Time `json:"stop_at,omitempty"`  // when it is stopped without an answer
	Asked   int        `json:"asked,omitempty"`    // questions so far
	Answer  string     `json:"answer,omitempty"`   // the session's last answer, or why it could not be asked
	Stopped string     `json:"stopped,omitempty"`  // why it was stopped, set when the check-in stops it
}

// CheckInNote says where a running job's check-ins stand: the open question and when the job stops without an
// answer, or when the next question comes. "" for a job that is never asked about.
func CheckInNote(j Job) string {
	if j.Request.CheckInSec == nil || *j.Request.CheckInSec <= 0 || j.StartedAt == nil {
		return ""
	}
	c := j.CheckIn
	if c != nil && c.AskedAt != nil && c.StopAt != nil {
		s := fmt.Sprintf("asked if still needed at %s: stopped at %s unless kept (daleq keep %s)",
			c.AskedAt.Local().Format("15:04"), c.StopAt.Local().Format("15:04"), j.ID)
		if c.Answer != "" && c.Answer != "KEEP" {
			s += "; " + c.Answer
		}
		return s
	}
	since := *j.StartedAt
	if c != nil && c.KeptAt != nil {
		since = *c.KeptAt
	}
	return "asked if still needed at " + since.Add(time.Duration(*j.Request.CheckInSec)*time.Second).Local().Format("15:04")
}

type NotifyState struct {
	Attempts int        `json:"attempts"`
	NextAt   *time.Time `json:"next_at,omitempty"`
	DoneAt   *time.Time `json:"done_at,omitempty"`
	GaveUp   bool       `json:"gave_up,omitempty"`
	Error    string     `json:"error,omitempty"`
}

// Snapshot is a job's source as git can rebuild it elsewhere: a commit, the commits the remote does not have (a
// bundle blob), and the uncommitted changes including untracked files (a patch blob).
type Snapshot struct {
	Remote string `json:"remote,omitempty"` // fetch URL of the repository's remote, if any
	Head   string `json:"head"`             // commit sha
	Bundle string `json:"bundle,omitempty"` // blob: commits not on the remote (all of them without one)
	Patch  string `json:"patch,omitempty"`  // blob: binary diff of the work tree against Head
	Rel    string `json:"rel"`              // the cwd relative to the repository's top, with forward slashes
	Size   int64  `json:"size,omitempty"`   // bytes of bundle + patch
	Full   bool   `json:"full,omitempty"`   // the bundle has all of the history: no node needs the remote
}

// Blobs lists the blobs a snapshot needs.
func (s *Snapshot) Blobs() []string {
	var out []string
	if s == nil {
		return out
	}
	for _, b := range []string{s.Bundle, s.Patch} {
		if b != "" {
			out = append(out, b)
		}
	}
	return out
}

// Input is another job's output a job starts with.
type Input struct {
	Job  string `json:"job"`          // job id (refs are resolved at submit)
	Name string `json:"name"`         // the output, as the upstream job declared it
	As   string `json:"as,omitempty"` // directory under the cwd to unpack into (default ".")
}

// Output is a kept output of a finished job.
type Output struct {
	Blob  string `json:"blob"`
	Size  int64  `json:"size"`
	Files int    `json:"files"`
}

// ValidID reports whether id has the form daleq gives job ids (20261110-215550-55d3): ids that come from the
// network name directories, so nothing else is accepted.
func ValidID(id string) bool {
	if len(id) != 20 || id[8] != '-' || id[15] != '-' {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case i == 8 || i == 15:
		case i < 15 && c >= '0' && c <= '9':
		case i > 15 && (c >= '0' && c <= '9' || c >= 'a' && c <= 'f'):
		default:
			return false
		}
	}
	return true
}

// AwakeStatus is whether a daemon or node is keeping its machine from sleeping, and why.
type AwakeStatus struct {
	State     string     `json:"state"`            // held, idle, off, capped, unsupported, failed
	Reason    string     `json:"reason,omitempty"` // e.g. "3 job(s): 20261111-…, …"
	Since     *time.Time `json:"since,omitempty"`
	Until     *time.Time `json:"until,omitempty"` // the cap
	Error     string     `json:"error,omitempty"`
	LastSleep string     `json:"last_sleep,omitempty"` // "slept 2h14m, until Nov 11 03:12" (detected from the clocks)
}
