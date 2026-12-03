// Package plugin defines how domain plugins (iOS simulators, Android emulators, QEMU VMs, …) plug into daleq.
//
// A plugin is Go code compiled into the daleq binary. It provides job types and, optionally, resource pools.
// A plugin job still runs under a per-job supervisor process: the supervisor calls the plugin's Run with an Env
// whose Exec runs each step as a watched command (wall clock, idle output, process-group kill) in the job's
// output.log, and whose Phase/Artifact calls are recorded as events. The supervisor writes the plugin's Result
// to result.json; the daemon folds it into the job.
//
// Resource pools are slots the daemon leases to jobs alongside the CPU/IO budget and locks: a job declares
// {"sim": 1} and gets e.g. slot "sim/2". A job that ends timed out, idle-killed or with an infrastructure
// error leaves its slot dirty; the daemon runs the plugin's Heal on it before anyone else gets it, and marks it
// broken after repeated failures.
package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Plugin is implemented by every plugin.
type Plugin interface {
	// Name is the plugin's id, used in requests ("plugin": "ios").
	Name() string
	// Pools lists the resource pools the plugin provides; may be empty.
	Pools(cfg json.RawMessage) ([]PoolSpec, error)
	// Prepare validates a job's arguments at submit time and says what the job needs. It runs in the daemon,
	// so it must be quick (no builds); it may read the filesystem (config files, fingerprints).
	Prepare(ctx context.Context, req PrepareRequest) (Prepared, error)
	// Run executes a job inside its supervisor. It must use env.Exec for anything that can hang.
	Run(ctx context.Context, env Env, job Job) Result
	// Heal brings a dirty slot back to ready; it runs inside a supervisor like a job, with the same Env.
	Heal(ctx context.Context, env Env, slot Slot) error
}

// PoolSpec describes a resource pool.
type PoolSpec struct {
	Name string   `json:"name"`          // e.g. "sim"
	Size int      `json:"size"`          // number of slots, named "<name>/1" … "<name>/<size>"
	IDs  []string `json:"ids,omitempty"` // optional external ids of the slots (e.g. simulator UDIDs), Size of them
	// Group and GroupMax bound the devices that are up at once across pools: on a node, at most GroupMax slots of
	// the pools sharing a Group are up (booted). A slot is brought up (Heal with SlotWarm) before a job or lease
	// gets it, and an idle up slot of another pool is shut down (Heal with SlotPark) when the group is full and
	// one of its pools needs a device. GroupMax 0: no limit, and no warm or park heals.
	Group    string `json:"group,omitempty"`
	GroupMax int    `json:"group_max,omitempty"`
}

// Slot is one leased resource.
type Slot struct {
	Pool  string   `json:"pool"` // the pool's key: its name, or name@node for a pool on another node
	Index int      `json:"index"`
	Mode  HealMode `json:"mode,omitempty"` // for Heal: what to do with the slot
}

// HealMode says what a Heal is for.
type HealMode string

const (
	SlotRepair HealMode = ""     // the slot is dirty (a job or lease ended badly): bring it back to a clean, usable state
	SlotWarm   HealMode = "warm" // a job or lease is about to get this unused slot: bring its device up
	SlotPark   HealMode = "park" // the slot is idle and its group needs room: shut its device down
)

// PoolName is the pool's name without the "@node" of a pool on another node.
func (s Slot) PoolName() string {
	if i := strings.IndexByte(s.Pool, '@'); i >= 0 {
		return s.Pool[:i]
	}
	return s.Pool
}

// ID is the slot's display name, "sim/2".
func (s Slot) ID() string { return fmt.Sprintf("%s/%d", s.Pool, s.Index) }

// SlotState is the health of a slot.
type SlotState string

const (
	SlotReady  SlotState = "ready"
	SlotBusy   SlotState = "busy"
	SlotDirty  SlotState = "dirty" // needs Heal before reuse
	SlotHeal   SlotState = "healing"
	SlotBroken SlotState = "broken" // Heal failed repeatedly; needs a human (daleq doctor)
)

// PrepareRequest is what Prepare sees.
type PrepareRequest struct {
	Cwd    string          `json:"cwd"`
	Args   json.RawMessage `json:"args"`
	Config json.RawMessage `json:"config,omitempty"` // the plugin's settings on the submitting machine
}

// Prepared is Prepare's answer: the normalised arguments and the job's needs.
type Prepared struct {
	Args       json.RawMessage `json:"args"`                // stored with the job, handed to Run
	Resources  map[string]int  `json:"resources,omitempty"` // pool → slots, e.g. {"sim": 1}
	Locks      []Lock          `json:"locks,omitempty"`     // added to the request's locks
	Weight     int             `json:"weight,omitempty"`    // CPU weight, if the plugin knows better
	Key        string          `json:"key,omitempty"`       // idempotency key, if the plugin knows better
	TimeoutSec int             `json:"timeout_sec,omitempty"`
	OS         string          `json:"os,omitempty"`    // the OS the job must run on, e.g. "darwin"
	Needs      []string        `json:"needs,omitempty"` // capabilities, e.g. "ios-sim"
}

// Lock mirrors model.Lock without importing it (plugins stay independent of the daemon's model).
type Lock struct {
	Name string `json:"name"`
	Mode string `json:"mode,omitempty"`
}

// Job is what Run sees.
type Job struct {
	ID    string          `json:"id"`
	Cwd   string          `json:"cwd"`
	Args  json.RawMessage `json:"args"`
	Slots []Slot          `json:"slots,omitempty"`
	Dir   string          `json:"dir"` // the job's directory: write artifacts here
}

// ExecOptions are the watchdogs and settings of one step.
type ExecOptions struct {
	Dir         string
	Env         map[string]string
	Timeout     time.Duration // 0 = no limit beyond the job's own
	IdleTimeout time.Duration // 0 = the job's default
	FailOn      string
	Capture     bool // also return the output
	Quiet       bool // keep the output out of output.log (e.g. machine-readable output that is parsed)
	// Shell says argv is one element, a command line for the platform's own shell (/bin/sh, cmd.exe on Windows),
	// which gets it as written. As an argument of cmd.exe it would have its double quotes escaped, and cmd.exe
	// does not read that escaping: `echo x >> "C:\some dir\f"` would fail.
	Shell bool
	// OnLine, if set, sees each line of output (without its newline) as it arrives, e.g. to count finished tests
	// for Env.Progress. It runs on the step's output reader, so it must be quick and must not call Exec.
	OnLine func(line string)
}

// ExecResult is the outcome of one step.
type ExecResult struct {
	ExitCode   int
	TimedOut   bool
	IdleKilled bool
	Cancelled  bool
	FailHit    string
	Duration   time.Duration
	Output     string // with Capture
}

// OK reports a clean zero exit.
func (r ExecResult) OK() bool {
	return r.ExitCode == 0 && !r.TimedOut && !r.IdleKilled && !r.Cancelled && r.FailHit == ""
}

// Env is the plugin's handle on its supervisor.
type Env interface {
	// Exec runs a command (argv, no shell; with ExecOptions.Shell, one command line for the platform's shell) as
	// one watched step. Output goes to the job's output.log.
	Exec(ctx context.Context, argv []string, opt ExecOptions) ExecResult
	// Phase records what the job is doing now ("building", "testing"); it shows in status and counts as
	// activity for the idle watchdog.
	Phase(name string)
	// Progress reports a real count of work done in the current phase ("tests", 37, 120); total 0 means not
	// known. It shows in status, wait and top. Counts only, never estimates. A new Phase clears it, as does an
	// empty label. Safe to call from an ExecOptions.OnLine callback.
	Progress(label string, done, total int)
	// Logf writes a line to output.log.
	Logf(format string, args ...any)
	// Cancelled reports whether the job is being cancelled.
	Cancelled() bool
	// Config is the plugin's section of daleq's config.json ("plugins": {"<name>": …}); may be empty.
	Config() json.RawMessage
}

// Status is the normalised outcome of a plugin job.
type Status string

const (
	Passed    Status = "passed"
	Failed    Status = "failed" // the work ran and found problems (tests failed)
	BuildFail Status = "build_failed"
	Timeout   Status = "timeout"
	Cancelled Status = "cancelled"
	Infra     Status = "error" // infrastructure: device, tool crash — the slot is healed before reuse
)

// Failure is one problem the job found.
type Failure struct {
	ID          string   `json:"id"`
	Message     string   `json:"message"`
	Attachments []string `json:"attachments,omitempty"`
}

// Result is what Run returns; the supervisor stores it as result.json.
type Result struct {
	Status    Status             `json:"status"`
	Summary   string             `json:"summary"`
	Counts    map[string]int     `json:"counts,omitempty"` // e.g. passed/failed/skipped
	Failures  []Failure          `json:"failures,omitempty"`
	Errors    []string           `json:"errors,omitempty"` // e.g. build errors
	Artifacts map[string]string  `json:"artifacts,omitempty"`
	Timings   map[string]float64 `json:"timings,omitempty"` // seconds per phase
	// Children asks the daemon to queue these jobs (e.g. test shards); the parent finishes when they all have.
	Children []json.RawMessage `json:"children,omitempty"`
}

// DirtiesSlot reports whether a result leaves the job's slots needing Heal.
func (r Result) DirtiesSlot() bool { return r.Status == Timeout || r.Status == Infra }

// ExitCode maps a status to the CLI exit codes (as simq: 0 passed, 1 failed, 2 build failed, 3 timeout, 4
// infrastructure, 5 cancelled).
func (s Status) ExitCode() int {
	switch s {
	case Passed:
		return 0
	case Failed:
		return 1
	case BuildFail:
		return 2
	case Timeout:
		return 3
	case Cancelled:
		return 5
	}
	return 4
}

var (
	regMu    sync.Mutex
	registry = map[string]Plugin{}
)

// Register adds a plugin; plugins call it from init.
func Register(p Plugin) {
	regMu.Lock()
	defer regMu.Unlock()
	if _, dup := registry[p.Name()]; dup {
		panic("plugin registered twice: " + p.Name())
	}
	registry[p.Name()] = p
}

// Get returns a registered plugin.
func Get(name string) (Plugin, bool) {
	regMu.Lock()
	defer regMu.Unlock()
	p, ok := registry[name]
	return p, ok
}

// Names lists registered plugins.
func Names() []string {
	regMu.Lock()
	defer regMu.Unlock()
	var out []string
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
