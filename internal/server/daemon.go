// Package server is the daleq daemon: it queues jobs, schedules them on a CPU pool and an IO pool, starts a
// supervisor per job, follows the supervisors' status files, and answers clients over a unix socket.
package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mr-wheelkers/daleq/internal/awake"
	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/buildout"
	"github.com/mr-wheelkers/daleq/internal/capability"
	"github.com/mr-wheelkers/daleq/internal/fingerprint"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/probe"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
)

// Config of the daemon, from config.json in daleq's home; zero values take the defaults.
type Config struct {
	CPUBudget     int `json:"cpu_budget,omitempty"`         // weight units of CPU jobs at once; default: cores
	IOSlots       int `json:"io_slots,omitempty"`           // IO jobs at once; default 32
	AgingMinutes  int `json:"aging_minutes,omitempty"`      // +1 priority per this many minutes queued; default 5
	StarvationMin int `json:"starvation_minutes,omitempty"` // a CPU job blocked this long stops back-filling; default 10
	MaxTimeoutSec int `json:"max_timeout_sec,omitempty"`    // cap on any job's timeout; default 6h
	ReuseHours    int `json:"reuse_hours,omitempty"`        // a success is reused by key for this long; default 24
	RetainDays    int `json:"retain_days,omitempty"`        // finished jobs and logs are pruned after; default 7
	// The build folders of jobs this machine runs for other machines of a cluster (internal/buildout) are removed
	// when unused for BuildOutputDays (default 7), or, least recently used first, while they take more than
	// BuildOutputGB (default 20); -1 = no such limit.
	BuildOutputDays int `json:"build_output_days,omitempty"`
	BuildOutputGB   int `json:"build_output_gb,omitempty"`
	PollMillis      int `json:"poll_millis,omitempty"`      // how often supervisors' status is read; default 500
	OrphanGraceSec  int `json:"orphan_grace_sec,omitempty"` // a started job without a live supervisor after this is orphaned; default 10
	LeaseSec        int `json:"lease_sec,omitempty"`        // a node that has not synced for this long counts as lost: nothing new is placed on it; default 30
	// LostGraceSec is how long the jobs of a lost node stay running in the coordinator's records, waiting for the
	// node to report again, before they end as orphaned; default 300, -1 = they end with the lease.
	LostGraceSec int `json:"lost_grace_sec,omitempty"`
	// Memory "off" stops the scheduler from holding jobs back for memory it measured or guessed; what a job asks
	// for with --memory is still counted.
	Memory string `json:"memory,omitempty"`
	// NoLocalNode leaves running jobs to nodes started separately (`daleq node`); the daemon only coordinates.
	NoLocalNode bool `json:"no_local_node,omitempty"`
	MaxLogMB    int  `json:"max_log_mb,omitempty"` // per-job output cap, keeping head and tail; default 200, -1 = no cap

	// Agent-held pool leases (daleq lease): the most a lease request may ask for, and the default.
	LeaseTTLSec   int `json:"lease_ttl_sec,omitempty"`   // holder quiet this long: queued jobs may reclaim it; default 120
	LeaseLapseSec int `json:"lease_lapse_sec,omitempty"` // holder quiet this long: the lease ends; default 900
	LeaseMaxSec   int `json:"lease_max_sec,omitempty"`   // a lease ends after this long, renewed or not; default 7200

	Plugins map[string]json.RawMessage `json:"plugins,omitempty"` // per-plugin configuration, by plugin name
	Tags    []string                   `json:"tags,omitempty"`    // this machine's node tags, for jobs that ask for them
	// StateEverySec is how often a cluster's coordinator refreshes the state snapshot nodes keep (default 300).
	StateEverySec int `json:"state_every_sec,omitempty"`
	// MaxBlobMB caps one blob a cluster member uploads to the coordinator (job outputs, snapshots); default 4096.
	MaxBlobMB int `json:"max_blob_mb,omitempty"`
	// KeepAwake: "auto" (default) keeps this machine from idle-sleeping while it has work that ends by itself;
	// "off" never. KeepAwakeMaxHours caps one unbroken hold (default 12).
	KeepAwake         string `json:"keep_awake,omitempty"`
	KeepAwakeMaxHours int    `json:"keep_awake_max_hours,omitempty"`
	// ReadyHosts are the hosts besides this machine that jobs' ready_http and ready_tcp probes may reach ("*" = any).
	// Default none: a job description must not make daleq probe the network.
	ReadyHosts []string `json:"ready_hosts,omitempty"`
	// Updates: "off" makes this machine, as a node, refuse the updates its cluster's coordinator offers
	// (daleq cluster update). Default: it installs them. Nothing updates unless the user asked on the coordinator.
	Updates string `json:"updates,omitempty"`
	// Discovery: "off" keeps a cluster's coordinator from answering, and a node from asking, "where is this
	// cluster's coordinator?" on the local network. Default: a coordinator answers, and a node that lost its
	// coordinator asks.
	Discovery string `json:"discovery,omitempty"`
}

func (c Config) withDefaults() Config {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.CPUBudget, runtime.NumCPU())
	def(&c.IOSlots, 32)
	def(&c.AgingMinutes, 5)
	def(&c.StarvationMin, 10)
	def(&c.MaxTimeoutSec, model.MaxTimeoutSec)
	def(&c.ReuseHours, 24)
	def(&c.RetainDays, 7)
	def(&c.PollMillis, 500)
	def(&c.OrphanGraceSec, 10)
	def(&c.LeaseSec, 30)
	if c.LostGraceSec == 0 {
		c.LostGraceSec = 300
	}
	def(&c.StateEverySec, 300)
	def(&c.MaxBlobMB, 4096)
	def(&c.LeaseTTLSec, 120)
	def(&c.LeaseLapseSec, 900)
	def(&c.LeaseMaxSec, 7200)
	def(&c.KeepAwakeMaxHours, 12)
	if c.MaxLogMB == 0 {
		c.MaxLogMB = 200
	}
	if c.BuildOutputDays == 0 {
		c.BuildOutputDays = 7
	}
	if c.BuildOutputGB == 0 {
		c.BuildOutputGB = 20
	}
	return c
}

// BuildLimits are the limits on build output jobs left behind.
func (c Config) BuildLimits() buildout.Limits {
	return buildout.Limits{MaxAge: time.Duration(c.BuildOutputDays) * 24 * time.Hour, MaxBytes: int64(c.BuildOutputGB) * 1e9}
}

// Launcher starts the supervisor of a job and returns its pid.
type Launcher func(paths store.Paths, id string) (int, error)

// Daemon is the scheduler and bookkeeper. All exported methods are safe for concurrent use.
type Daemon struct {
	Paths  store.Paths
	Config Config
	Launch Launcher
	// SignalSupervisor optionally nudges a supervisor to cancel. Off by default: supervisors poll their cancel
	// file, and a signal to a recorded pid could hit an unrelated process after pid reuse.
	SignalSupervisor func(pid int)
	Now              func() time.Time
	Logf             func(format string, args ...any)

	mu      sync.Mutex
	jobs    map[string]*model.Job
	seq     int64
	changed chan struct{} // closed and replaced on every change, to wake waiters
	live    map[string]*liveInfo
	stop    chan struct{}
	loops   sync.WaitGroup // the goroutines of Start, which Stop waits for

	notifying   map[string]bool // callbacks in flight
	releaseLock func()          // the daemon lock, once serving

	// Awake holds this machine awake while jobs that count are active (nil = never; tests leave it nil).
	Awake awake.Holder
	awake awakeState

	// NodeID names this machine's node (its hostname by default).
	NodeID string
	// ClusterPort is the port this coordinator serves the cluster on ("" = not in a cluster).
	ClusterPort string
	// ClusterAddr is the host:port this coordinator advertises (cluster.json's coordinator): first in the peers
	// it hands nodes, so a node that loses it tries the address everyone joined with before any other name.
	ClusterAddr string
	nodes       map[string]*nodeState
	starts      map[string]StartOrder // assigned to a node, not yet handed to it
	cancelSent  map[string]bool
	stopSent    map[string]bool // jobs a node was told to stop because they ended here (logged once)
	lastPoll    time.Time       // wall clock of the last poll: a long gap means this daemon did not run (forgiveStallLocked)
	pools       map[string]*Pool
	savedPools  map[string]*Pool  // pools.json as loaded: other nodes' pools come back from it
	leaseWaits  map[string]int    // pool key → agent leases waiting for a slot of it (demand for group-limited pools)
	waiting     map[string]string // queued job → why it has not started (from the last scheduling pass)
	move        *moveState        // handing the coordinator role to another node
	update      *UpdateOffer      // the update nodes are offered (daleq cluster update), or nil
	stateBlob   string            // the latest state snapshot (for nodes to keep)
	stateAt     time.Time
	peerAddrs   map[string]string           // node → the address its calls come from
	demote      chan struct{}               // closed when this daemon should become a node of the new coordinator
	homeID      string                      // this home's id; nodes with another id have their own files
	mirrors     map[string]*store.LogWriter // open log mirrors of jobs running on own-home nodes
	joins       joinLimiter                 // join attempts per address (the one call without a certificate)
	// fresh holds tool versions detected on this machine at submit time (jobs that need tools), newer than the node
	// agent's full detection, which runs every 30 minutes.
	fresh       map[string]freshTool
	detectCache map[detectKey]freshTool

	// handedTo is, per job, the state a wait call last returned to its caller (handed.go).
	handedTo map[string]model.State
}

// freshTool is one tool as a submit-time detection found it.
type freshTool struct {
	version string
	present bool
	at      time.Time
}

// freshFor is how long a submit-time detection overrides the node's own report.
const freshFor = 30 * time.Minute

// detectCacheFor is how long one detection answers later submits with the same PATH: a burst of submits runs
// `go version` once.
const detectCacheFor = 10 * time.Second

type detectKey struct{ path, name string }

// detectTools detects the named tools in path, from a short cache when it can.
func (d *Daemon) detectTools(names []string, path string) (map[string]string, map[string]bool) {
	versions, present := map[string]string{}, map[string]bool{}
	var missing []string
	now := d.Now()
	d.mu.Lock()
	for _, n := range names {
		if c, ok := d.detectCache[detectKey{path, n}]; ok && now.Sub(c.at) < detectCacheFor {
			present[n] = c.present
			if c.present {
				versions[n] = c.version
			}
			continue
		}
		missing = append(missing, n)
	}
	d.mu.Unlock()
	if len(missing) == 0 {
		return versions, present
	}
	v, p := capability.DetectOnly(missing, path)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.detectCache == nil {
		d.detectCache = map[detectKey]freshTool{}
	}
	for n, ok := range p {
		present[n] = ok
		if ok {
			versions[n] = v[n]
		}
		d.detectCache[detectKey{path, n}] = freshTool{version: v[n], present: ok, at: now}
	}
	return versions, present
}

type liveInfo struct {
	lastOutput *time.Time
	phase      string
	progress   *model.Progress
}

// New loads the jobs on disk and returns a daemon ready to Start.
func New(paths store.Paths, cfg Config, launch Launcher) (*Daemon, error) {
	if err := paths.Ensure(); err != nil {
		return nil, err
	}
	d := &Daemon{Paths: paths, Config: cfg.withDefaults(), Launch: launch, Now: time.Now,
		Logf: func(string, ...any) {}, jobs: map[string]*model.Job{}, changed: make(chan struct{}),
		live: map[string]*liveInfo{}, stop: make(chan struct{}), notifying: map[string]bool{},
		NodeID: LocalNodeID(), nodes: map[string]*nodeState{}, starts: map[string]StartOrder{}, cancelSent: map[string]bool{}, stopSent: map[string]bool{},
		homeID: paths.HomeID(), mirrors: map[string]*store.LogWriter{}, waiting: map[string]string{},
		peerAddrs: map[string]string{}, demote: make(chan struct{})}
	jobs, problems := paths.LoadAll()
	for _, p := range problems {
		d.Logf("unreadable job record moved aside: %s", p)
	}
	for _, j := range jobs {
		d.jobs[j.ID] = j
		if j.Seq >= d.seq {
			d.seq = j.Seq
		}
	}
	for _, j := range d.jobs {
		if j.Node == "" && (j.State == model.Running || j.State == model.Ready) {
			j.Node = d.NodeID // a record from before nodes existed: it ran here
		}
	}
	d.initPools()
	return d, nil
}

// Start begins scheduling and following supervisors. Jobs that were running when the daemon stopped are
// picked up again: their supervisors kept going on their own.
func (d *Daemon) Start() {
	d.mu.Lock()
	d.scheduleLocked()
	d.mu.Unlock()
	if !d.Config.NoLocalNode {
		agent := &NodeAgent{Paths: d.Paths, Info: d.LocalNodeInfo(), Launch: d.Launch, Signal: d.SignalSupervisor,
			Coord: direct{d}, Every: time.Duration(d.Config.PollMillis) * time.Millisecond, Logf: d.Logf,
			Detect: true, PluginConfig: d.Config.Plugins, Builds: d.Config.BuildLimits(),
			Wake: func() <-chan struct{} {
				d.mu.Lock()
				defer d.mu.Unlock()
				return d.changed
			}}
		d.loops.Add(1)
		go func() {
			defer d.loops.Done()
			agent.Run(d.stop)
		}()
	}
	d.loops.Add(1)
	go func() {
		defer d.loops.Done()
		t := time.NewTicker(time.Duration(d.Config.PollMillis) * time.Millisecond)
		defer t.Stop()
		lastPrune := time.Time{}
		for {
			select {
			case <-d.stop:
				return
			case <-t.C:
				d.poll()
				d.keepAwake()
				if time.Since(lastPrune) > time.Hour {
					lastPrune = time.Now()
					d.Prune()
				}
			}
		}
	}()
}

// Stop ends the background loop (running supervisors are not touched) and lets the machine sleep again.
func (d *Daemon) Stop() {
	close(d.stop)
	// A round that was under way finishes first: it may still save a job, and after Stop nothing writes to the
	// home. Not for ever: a sync held up by a dead network must not hold the shutdown.
	ended := make(chan struct{})
	go func() { d.loops.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		d.Logf("stop: a round was still under way after 5s")
	}
	d.releaseAwake()
	// The log mirrors of jobs still running on other nodes: left open, their files could not be removed on Windows.
	// A sync that arrives after this opens the one it needs again.
	d.mu.Lock()
	for id := range d.mirrors {
		d.closeMirrorLocked(id)
	}
	d.mu.Unlock()
}

func (d *Daemon) notifyLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *Daemon) saveLocked(j *model.Job) {
	if err := d.Paths.SaveJob(j); err != nil {
		d.Logf("save %s: %v", j.ID, err)
	}
}

// ErrNotFound is returned for an unknown job id or key; ErrBadRequest for a request that cannot be run.
var (
	ErrNotFound   = errors.New("no such job")
	ErrBadRequest = errors.New("bad request")
)

// normalize validates a request and fills in defaults.
func (d *Daemon) normalize(r model.Request) (model.Request, error) {
	if r.Schema > model.SchemaVersion {
		return r, fmt.Errorf("request schema %d is newer than this daemon's %d; update daleq", r.Schema, model.SchemaVersion)
	}
	r.Schema = model.SchemaVersion
	if strings.TrimSpace(r.Cmd) == "" {
		if r.Plugin == "" {
			return r, errors.New("cmd is empty")
		}
		r.Cmd = "[" + r.Plugin + "]"
	}
	if r.Cwd == "" {
		return r, errors.New("cwd is required")
	}
	if !filepath.IsAbs(r.Cwd) && !(r.Prepared && absAnywhere(r.Cwd)) {
		return r, fmt.Errorf("cwd must be absolute: %s", r.Cwd)
	}
	if fi, err := os.Stat(r.Cwd); !r.Prepared && (err != nil || !fi.IsDir()) {
		return r, fmt.Errorf("cwd is not a directory: %s", r.Cwd)
	}
	switch r.Kind {
	case "":
		r.Kind = model.CPU
	case model.CPU, model.IO:
	default:
		return r, fmt.Errorf("kind is cpu or io, not %q", r.Kind)
	}
	if r.Weight <= 0 {
		r.Weight = 1
	}
	if r.CheckInSec != nil && *r.CheckInSec < 0 {
		v := 0
		r.CheckInSec = &v
	}
	if r.HasReadyCheck() && r.TimeoutSec <= 0 && r.CheckInSec == nil {
		// A server: it is needed as long as someone uses it, which a wall clock cannot know. It runs until it is
		// no longer wanted (asked every hour), up to the daemon's longest timeout.
		v := model.DefaultCheckInSec
		r.CheckInSec, r.TimeoutSec = &v, d.Config.MaxTimeoutSec
	}
	if r.TimeoutSec <= 0 {
		r.TimeoutSec = model.DefaultTimeoutSec
	}
	if r.TimeoutSec > d.Config.MaxTimeoutSec {
		r.TimeoutSec = d.Config.MaxTimeoutSec
	}
	if r.IdleTimeoutSec == nil {
		v := model.DefaultIdleTimeoutSec
		r.IdleTimeoutSec = &v
	} else if *r.IdleTimeoutSec < 0 {
		v := 0
		r.IdleTimeoutSec = &v
	}
	if r.Notify == "claude" && r.Session == "" {
		return r, errors.New(`notify "claude" needs the submitting session id (session)`)
	}
	for _, re := range []string{r.FailOn, r.ReadyOn} {
		if re != "" {
			if _, err := regexp.Compile(re); err != nil {
				return r, fmt.Errorf("bad regex %q: %v", re, err)
			}
		}
	}
	if err := fingerprint.CheckGlobs(r.ReuseOn); err != nil {
		return r, err
	}
	if err := probe.Validate(r.ReadyHTTP, r.ReadyTCP, d.Config.ReadyHosts); err != nil {
		return r, err
	}
	for i := range r.Locks {
		if r.Locks[i].Name == "" {
			return r, errors.New("lock without a name")
		}
		switch r.Locks[i].Mode {
		case "":
			r.Locks[i].Mode = model.Exclusive
		case model.Exclusive, model.Shared:
		default:
			return r, fmt.Errorf("lock mode is exclusive or shared, not %q", r.Locks[i].Mode)
		}
		switch r.Locks[i].Scope {
		case "":
			r.Locks[i].Scope = model.ScopeNode
		case model.ScopeNode, model.ScopeCluster:
		default:
			return r, fmt.Errorf("lock scope is node or cluster, not %q", r.Locks[i].Scope)
		}
	}
	if r.Shell != "" {
		known := false
		for _, sh := range proc.Shells {
			known = known || sh == r.Shell
		}
		if !known {
			return r, fmt.Errorf("unknown shell %q (one of %v)", r.Shell, proc.Shells)
		}
		goos, need := proc.ShellNeeds(r.Shell)
		if goos != "" && r.OS == "" {
			r.OS = goos
		}
		if need != "" && !contains(r.Needs, need) {
			r.Needs = append(r.Needs, need)
		}
	}
	for _, n := range r.Needs {
		if _, err := capability.ParseNeed(n); err != nil {
			return r, err
		}
	}
	return r, nil
}

// autoKey derives an idempotency key from what makes two submits "the same task".
func autoKey(r model.Request) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00", r.Cmd, r.Cwd, r.Plugin, r.Args)
	for _, a := range r.After {
		fmt.Fprintf(h, "after=%s\x00", a)
	}
	for _, in := range r.Inputs {
		fmt.Fprintf(h, "in=%s/%s>%s\x00", in.Job, in.Name, in.As)
	}
	for _, o := range r.Outputs {
		fmt.Fprintf(h, "out=%s\x00", o)
	}
	// Where it may run is part of what it is: the same command for another OS is another task.
	fmt.Fprintf(h, "place=%s/%s/%s/%s/%v/%v\x00", r.OS, r.Arch, r.Node, r.Shell, r.Needs, r.Tags)
	keys := make([]string, 0, len(r.Env))
	for k := range r.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\x00", k, r.Env[k])
	}
	return "auto:" + hex.EncodeToString(h.Sum(nil))[:16]
}

func newID(at time.Time) string {
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	return at.UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// Submit queues a request, or attaches to an earlier job with the same key and source fingerprint that is still
// active or finished successfully (unless Force).
// FinishedRunReusable reports whether a finished success of r can stand in for running r again. A build or test
// leaves its result behind; a server (ready_on), a VM or a poll (io without declared outputs) is worth only its
// running process or its answer now, so resubmitting one after it ended runs it again.
func FinishedRunReusable(r model.Request) bool {
	return !r.HasReadyCheck() && (r.Kind != model.IO || len(r.Outputs) > 0)
}

func (d *Daemon) Submit(r model.Request) (model.View, error) {
	r, err := d.normalize(r)
	if err == nil && r.Plugin != "" && !r.Prepared {
		if r, err = d.prepare(r); err == nil { // outside the lock: it may read the project
			r, err = d.normalize(r)
		}
	}
	if err != nil {
		return model.View{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	fp := r.SourceFingerprint
	if !r.Prepared {
		fp, r.ReuseFallback = fingerprint.Scoped(r.Cwd, r.Cmd, r.Outputs, r.ReuseOn) // outside the lock: it runs git
	}
	var detected map[string]string
	var present map[string]bool
	// Only a submit from this machine can be probed here: another machine's PATH names its tools, not ours, and
	// placement judges remote nodes by the capabilities they report.
	local := r.Origin == "" || r.Origin == d.NodeID
	if names := capability.NeedNames(r.Needs); len(names) > 0 && !d.Config.NoLocalNode && local {
		detected, present = d.detectTools(names, r.Path) // outside the lock: it runs the tools
	}
	key := r.Key
	switch key {
	case "-":
		key = ""
	case "":
		key = autoKey(r)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.noteFreshLocked(detected, present)
	if t := d.movingLocked(); t != "" {
		return model.View{}, fmt.Errorf("%w: the coordinator is moving to %s; submit again in a moment", ErrBusy, t)
	}
	if r.Origin == "" {
		r.Origin = d.NodeID
	}
	if r.OriginHost == "" {
		r.OriginHost = d.originHostLocked(r.Origin)
	}
	if r.OriginOS == "" {
		r.OriginOS = d.originOSLocked(r.Origin)
	}
	if err := d.resolvePipelineLocked(&r); err != nil {
		return model.View{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	if r.Key == "" {
		key = autoKey(r) // with the upstream job ids resolved: a new upstream run means a new run here
	}
	if err := d.checkResourcesLocked(r); err != nil {
		return model.View{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	for _, sha := range r.Snapshot.Blobs() {
		if !blob.Valid(sha) || !blob.In(d.Paths.Root).Has(sha) {
			return model.View{}, fmt.Errorf("%w: snapshot blob %s is not on the coordinator (upload it first)", ErrBadRequest, sha)
		}
	}
	if err := d.placementCheckLocked(r); err != nil {
		return model.View{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	now := d.Now()
	var latestSkipped *model.Job
	toolsChanged := ""
	if key != "" {
		var match *model.Job
		userKey := r.Key != "" // auto keys already include cmd and cwd
		for _, j := range d.jobs {
			if j.Key != key || j.CancelRequested {
				continue
			}
			// A key the caller chose belongs to one directory: another repository (or worktree) using the same
			// name gets a job of its own instead of attaching to this one.
			if userKey && (j.Request.Cwd != r.Cwd || j.Request.Origin != r.Origin) {
				continue
			}
			if userKey && j.State.Active() && j.Request.Cmd != r.Cmd {
				return model.View{}, fmt.Errorf("%w: key %q is held by %s job %s, which runs a different command (%q); "+
					"use another key, or cancel that job first", ErrBadRequest, key, j.State, j.ID, j.Request.Cmd)
			}
			// An active job is joined by key alone: two copies of one build at once is the worse mistake (and a
			// running job may change the tree itself). A finished success is reused only for the same, known
			// source tree, and only when its result outlives it (see FinishedRunReusable).
			reusable := j.State.Active() ||
				(!r.Force && FinishedRunReusable(r) && fp != "" && j.Fingerprint == fp && j.State == model.Succeeded &&
					j.FinishedAt != nil && now.Sub(*j.FinishedAt) < time.Duration(d.Config.ReuseHours)*time.Hour)
			if reusable && !j.State.Active() {
				// A result is only as good as the tools that made it: an upgraded go or python on its node reruns it.
				if changed := d.toolsChangedLocked(j, detected, present); changed != "" {
					if latestSkipped == nil || j.Seq > latestSkipped.Seq {
						latestSkipped, toolsChanged = j, changed
					}
					reusable = false
				}
			}
			if reusable && (match == nil || j.Seq > match.Seq) {
				match = j
			}
		}
		if match != nil {
			match.AddEvent(now, "resubmitted; attached (key %s)", key)
			d.saveLocked(match)
			v := d.viewLocked(match)
			v.Attached = true
			// Joined a run that started from another source tree: it does not test the caller's changes.
			v.SourceChanged = match.State.Active() && fp != "" && match.Fingerprint != "" && match.Fingerprint != fp
			if !match.State.Active() {
				// The key that matched is this submit's: what it covered, and why its reuse_on fell back if it did.
				v.Request.ReuseOn, v.Request.ReuseFallback = r.ReuseOn, r.ReuseFallback
			}
			return v, nil
		}
	}
	d.seq++
	j := &model.Job{Schema: model.SchemaVersion, ID: newID(now), Seq: d.seq, Key: key, Fingerprint: fp, Request: r,
		State: model.Queued, SubmittedAt: now.UTC()}
	j.AddEvent(now, "submitted (%s, weight %d, priority %d)", r.Kind, r.Weight, r.Priority)
	if r.ReuseFallback != "" {
		j.AddEvent(now, "%s", r.ReuseFallback)
	}
	for name, v := range detected { // what it will run with here, looked up in its own PATH (a remote node replaces them)
		if v != "" {
			if j.Tools == nil {
				j.Tools = map[string]string{}
			}
			j.Tools[name] = v
		}
	}
	if toolsChanged != "" {
		j.ToolsChanged = toolsChanged
		j.AddEvent(now, "not reusing %s: tools changed (%s)", latestSkipped.ID, toolsChanged)
	}
	if err := os.MkdirAll(d.Paths.JobDir(j.ID), 0o700); err != nil {
		return model.View{}, err
	}
	d.jobs[j.ID] = j
	d.saveLocked(j)
	d.scheduleLocked()
	d.notifyLocked()
	return d.viewLocked(j), nil
}

// effectivePriority adds one point per AgingMinutes queued, so nothing starves forever.
func (d *Daemon) effectivePriority(j *model.Job, now time.Time) int {
	return j.Request.Priority + int(now.Sub(j.SubmittedAt)/(time.Duration(d.Config.AgingMinutes)*time.Minute))
}

// queueLocked returns queued jobs in the order they are considered.
func (d *Daemon) queueLocked(now time.Time) []*model.Job {
	var q []*model.Job
	for _, j := range d.jobs {
		if j.State == model.Queued {
			q = append(q, j)
		}
	}
	sort.Slice(q, func(a, b int) bool {
		pa, pb := d.effectivePriority(q[a], now), d.effectivePriority(q[b], now)
		if pa != pb {
			return pa > pb
		}
		return q[a].Seq < q[b].Seq
	})
	return q
}

type lockState struct {
	exclusive bool
	shared    int
}

// startLocked hands a job to a node.
func (d *Daemon) startLocked(j *model.Job, node string, now time.Time) {
	r := j.Request
	spec := supervisor.Spec{Cmd: r.Cmd, Cwd: r.Cwd, Env: r.Env, Kind: string(r.Kind), TimeoutSec: r.TimeoutSec, IdleTimeoutSec: *r.IdleTimeoutSec,
		FailOn: r.FailOn, ReadyOn: r.ReadyOn, OkExit: r.OkExit, Path: r.Path, Plugin: r.Plugin, Args: r.Args, Shell: r.Shell}
	spec.ReadyHTTP, spec.ReadyTCP, spec.ReadyCmd, spec.ReadyHosts = r.ReadyHTTP, r.ReadyTCP, r.ReadyCmd, d.Config.ReadyHosts
	if r.Kind != model.IO {
		spec.CPUs = max(r.Weight, 1)
	}
	if d.Config.MaxLogMB > 0 {
		spec.LogCapBytes = int64(d.Config.MaxLogMB) << 20
	}
	if r.Plugin != "" {
		spec.PluginConfig = d.Config.Plugins[r.Plugin]
	}
	for _, sl := range j.Slots {
		spec.Slots = append(spec.Slots, plugin.Slot{Pool: sl.Pool, Index: sl.Index})
	}
	if env := d.slotEnvLocked(j.Slots); len(env) > 0 {
		spec.Env = map[string]string{}
		for k, v := range r.Env {
			spec.Env[k] = v
		}
		for k, v := range env {
			spec.Env[k] = v
		}
	}
	if r.HealSlot != nil {
		spec.Heal = &plugin.Slot{Pool: r.HealSlot.Pool, Index: r.HealSlot.Index, Mode: plugin.HealMode(r.HealMode)}
		spec.Cwd = "" // the node runs heals in its own home
	}
	t := now.UTC()
	j.State, j.StartedAt, j.Node = model.Running, &t, node
	if names := capability.NeedNames(r.Needs); len(names) > 0 && (node != d.NodeID || len(j.Tools) == 0) {
		j.Tools = nil
		if caps, known := d.nodeCapsLocked(node); known {
			for _, n := range names {
				if v, ok := caps[n]; ok && v != "" {
					if j.Tools == nil {
						j.Tools = map[string]string{}
					}
					j.Tools[n] = v
				}
			}
		}
	}
	j.AddEvent(now, "assigned to node %s", node)
	// On disk before the node gets it: a crash right after must not run the command twice (it ends orphaned).
	d.saveLocked(j)
	spec.Outputs = r.Outputs
	o := StartOrder{ID: j.ID, Spec: spec, Inputs: d.stageInputsLocked(j), KeepAwake: CountsForAwake(r)}
	if r.Snapshot != nil && !r.Here {
		o.Snapshot, o.OriginHost, o.OriginOS = r.Snapshot, r.OriginHost, r.OriginOS
	}
	d.starts[j.ID] = o
	d.notifyLocked()
}

func (d *Daemon) finishLocked(j *model.Job, now time.Time, s model.State, code *int, reason string) {
	delete(d.starts, j.ID)
	delete(d.cancelSent, j.ID)
	d.closeMirrorLocked(j.ID)
	t := now.UTC()
	if s == model.Cancelled && j.CheckIn != nil && j.CheckIn.Stopped != "" {
		reason = j.CheckIn.Stopped
	}
	j.State, j.FinishedAt, j.ExitCode, j.KillReason = s, &t, code, reason
	what := "finished: " + string(s)
	if code != nil {
		what += fmt.Sprintf(" (exit %d)", *code)
	}
	if reason != "" {
		what += " — " + reason
	}
	j.AddEvent(now, "%s", what)
	if j.Request.Plugin != "" {
		if data, err := os.ReadFile(d.Paths.Result(j.ID)); err == nil {
			j.Result = json.RawMessage(data)
		}
	}
	d.releaseLocked(j, s)
	d.armNotifyLocked(j, now)
	d.saveLocked(j)
	d.notifyLocked()
}

// poll expires the leases of silent nodes and schedules freed capacity; nodes report on their jobs through Sync.
func (d *Daemon) poll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.Now()
	d.forgiveStallLocked(time.Now())
	d.expireLeasesLocked(now)
	d.lapseAgentLeasesLocked(now)
	d.scheduleLocked()
	d.notifyDueLocked(now)
	d.checkInsLocked(now)
	go d.refreshState()
}

// Resolve finds a job by id, by key (latest), or by a unique id prefix/suffix.
func (d *Daemon) Resolve(ref string) (*model.Job, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.resolveLocked(ref)
}

func (d *Daemon) resolveLocked(ref string) (*model.Job, error) {
	if j, ok := d.jobs[ref]; ok {
		return j, nil
	}
	var byKey *model.Job
	for _, j := range d.jobs {
		if j.Key == ref && (byKey == nil || j.Seq > byKey.Seq) {
			byKey = j
		}
	}
	if byKey != nil {
		return byKey, nil
	}
	var matches []*model.Job
	for id, j := range d.jobs {
		if ref != "" && (strings.HasPrefix(id, ref) || strings.HasSuffix(id, ref)) {
			matches = append(matches, j)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%w: %q matches %d jobs", ErrBadRequest, ref, len(matches))
	}
	return nil, fmt.Errorf("%w: %s", ErrNotFound, ref)
}

// Status returns a job's view.
func (d *Daemon) Status(ref string) (model.View, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j, err := d.resolveLocked(ref)
	if err != nil {
		return model.View{}, err
	}
	return d.viewLocked(j), nil
}

func (d *Daemon) viewLocked(j *model.Job) model.View {
	v := model.View{Job: *j}
	v.Events = append([]model.Event(nil), j.Events...)
	v.LogSize = d.Paths.LogSize(j.ID)
	v.LogDropped = d.Paths.LogDropped(j.ID)
	if j.State == model.Queued {
		v.Waiting = d.waiting[j.ID]
		for i, q := range d.queueLocked(d.Now()) {
			if q.ID == j.ID {
				i := i
				v.Position = &i
				break
			}
		}
	}
	if l := d.live[j.ID]; l != nil && j.State.Active() {
		v.LastOutputAt, v.Phase, v.Progress = l.lastOutput, l.phase, l.progress
	}
	if j.StartedAt != nil {
		end := d.Now()
		if j.FinishedAt != nil {
			end = *j.FinishedAt
		}
		s := end.Sub(*j.StartedAt).Seconds()
		v.DurationSec = &s
	}
	if j.State.Terminal() {
		v.Tail = d.Paths.TailLines(j.ID, 30)
	}
	v.Handed = d.handedTo[j.ID]
	return v
}

// List returns active jobs and the most recent finished ones.
func (d *Daemon) List(limit int, all bool) []model.View {
	d.mu.Lock()
	defer d.mu.Unlock()
	var active, done []*model.Job
	for _, j := range d.jobs {
		if j.State.Active() {
			active = append(active, j)
		} else if all || limit > 0 {
			done = append(done, j)
		}
	}
	sort.Slice(active, func(a, b int) bool { return active[a].Seq < active[b].Seq })
	sort.Slice(done, func(a, b int) bool { return done[a].Seq > done[b].Seq })
	if !all && len(done) > limit {
		done = done[:limit]
	}
	var out []model.View
	for _, j := range append(active, done...) {
		v := d.viewLocked(j)
		v.Events = nil
		v.Tail = ""
		out = append(out, v)
	}
	return out
}

// Count is how many jobs the daemon keeps, finished ones included.
func (d *Daemon) Count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.jobs)
}

// Cancel stops a job: a queued one at once, a running one through its supervisor.
func (d *Daemon) Cancel(ref string) (model.View, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j, err := d.resolveLocked(ref)
	if err != nil {
		return model.View{}, err
	}
	now := d.Now()
	switch j.State {
	case model.Queued:
		j.CancelRequested = true
		d.finishLocked(j, now, model.Cancelled, nil, "cancelled before it started")
		d.scheduleLocked()
	case model.Running, model.Ready:
		if !j.CancelRequested {
			j.CancelRequested = true
			j.AddEvent(now, "cancel requested")
			d.saveLocked(j) // the node writes the cancel marker on its next sync
			d.notifyLocked()
		}
	}
	return d.viewLocked(j), nil
}

// MaxWait is the longest a single Wait call blocks.
const MaxWait = 120 * time.Second

// Wait blocks until the job finishes (or, with untilReady, is ready), or maxWait passes, and returns its view.
func (d *Daemon) Wait(ref string, maxWait time.Duration, untilReady bool) (model.View, error) {
	if maxWait <= 0 || maxWait > MaxWait {
		maxWait = MaxWait
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	for {
		d.mu.Lock()
		j, err := d.resolveLocked(ref)
		if err != nil {
			d.mu.Unlock()
			return model.View{}, err
		}
		if j.State.Terminal() || (untilReady && j.State == model.Ready) {
			d.handLocked(j)
			v := d.viewLocked(j)
			d.mu.Unlock()
			return v, nil
		}
		ch := d.changed
		ref = j.ID // a key could start matching a newer job; stay on this one
		d.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			return d.handed(ref)
		}
	}
}

// LogChunk is a slice of a job's output.
type LogChunk struct {
	Text       string      `json:"text"`
	Offset     int64       `json:"offset"`
	NextOffset int64       `json:"next_offset"`
	Size       int64       `json:"size"`
	EOF        bool        `json:"eof"` // the job is finished and everything has been read
	State      model.State `json:"state"`
	// With a time window: how the daemon read it. EOF then also means the window has ended and is read through.
	Window *LogWindow `json:"window,omitempty"`
}

// Logs reads output: from offset (up to maxBytes), or the last tailLines lines when tailLines > 0.
func (d *Daemon) Logs(ref string, offset, maxBytes int64, tailLines int) (LogChunk, error) {
	return d.LogsIn(ref, offset, maxBytes, tailLines, LogOptions{})
}

// LogsIn is Logs of the output written in a time window.
func (d *Daemon) LogsIn(ref string, offset, maxBytes int64, tailLines int, o LogOptions) (LogChunk, error) {
	if o.Before != 0 || o.After != 0 {
		return LogChunk{}, fmt.Errorf("%w: context is the lines around a grep match: pass grep too", ErrBadRequest)
	}
	j, err := d.Resolve(ref)
	if err != nil {
		return LogChunk{}, err
	}
	d.mu.Lock()
	state := j.State
	d.mu.Unlock()
	size := d.Paths.LogSize(j.ID)
	win, err := d.logWindow(j, o, size)
	if err != nil {
		return LogChunk{}, err
	}
	if maxBytes <= 0 || maxBytes > 1<<20 {
		maxBytes = 64 * 1024
	}
	if win != nil {
		done := state.Terminal() || win.closed
		if tailLines > 0 {
			text := d.Paths.TailLinesIn(j.ID, tailLines, win.From, win.To)
			return LogChunk{Text: text, Offset: win.To - int64(len(text)), NextOffset: win.To, Size: size,
				EOF: done, State: state, Window: win}, nil
		}
		offset = min(max(offset, win.From), win.To)
		c := LogChunk{Offset: offset, NextOffset: offset, Size: size, EOF: done, State: state, Window: win}
		if offset < win.To {
			data, next, err := d.Paths.ReadLog(j.ID, offset, min(maxBytes, win.To-offset))
			if err != nil {
				return LogChunk{}, err
			}
			c.Text, c.NextOffset, c.EOF = string(data), next, done && next >= win.To
		}
		return c, nil
	}
	if tailLines > 0 {
		text := d.Paths.TailLines(j.ID, tailLines)
		return LogChunk{Text: text, Offset: size - int64(len(text)), NextOffset: size, Size: size,
			EOF: state.Terminal(), State: state}, nil
	}
	data, next, err := d.Paths.ReadLog(j.ID, offset, maxBytes)
	if err != nil {
		return LogChunk{}, err
	}
	return LogChunk{Text: string(data), Offset: offset, NextOffset: next, Size: size,
		EOF: state.Terminal() && next >= size, State: state}, nil
}

// Prune removes finished jobs older than RetainDays, with their logs.
func (d *Daemon) Prune() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	cutoff := d.Now().Add(-time.Duration(d.Config.RetainDays) * 24 * time.Hour)
	var removed []string
	for id, j := range d.jobs {
		if j.State.Terminal() && j.FinishedAt != nil && j.FinishedAt.Before(cutoff) {
			if err := os.RemoveAll(d.Paths.JobDir(id)); err == nil {
				delete(d.jobs, id)
				delete(d.handedTo, id)
				removed = append(removed, id)
			}
		}
	}
	sort.Strings(removed)
	if len(removed) > 0 { // and the blobs no remaining job needs (an hour's grace for submits in flight)
		keep := map[string]bool{}
		for _, j := range d.jobs {
			for _, sha := range j.Request.Snapshot.Blobs() {
				keep[sha] = true
			}
			for _, o := range j.Outputs {
				keep[o.Blob] = true
			}
		}
		blob.In(d.Paths.Root).GC(keep, time.Hour)
	}
	return removed
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// WithDefaults fills in the defaults of every unset setting.
func (c Config) WithDefaults() Config { return c.withDefaults() }

// absAnywhere reports a path that is absolute on some OS: a request prepared on a Windows node carries C:\...,
// which a coordinator on macOS or Linux would not call absolute.
func absAnywhere(p string) bool {
	return strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\\`) ||
		(len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') && (p[0]|0x20 >= 'a' && p[0]|0x20 <= 'z'))
}

// noteFreshLocked records a submit-time detection of this machine's tools.
func (d *Daemon) noteFreshLocked(versions map[string]string, present map[string]bool) {
	if len(present) == 0 {
		return
	}
	if d.fresh == nil {
		d.fresh = map[string]freshTool{}
	}
	at := d.Now()
	for name, ok := range present {
		d.fresh[name] = freshTool{version: versions[name], present: ok, at: at}
	}
}

// freshLocked reports whether a recent submit detected this tool here (present or not).
func (d *Daemon) freshLocked(name string) bool {
	f, ok := d.fresh[name]
	return ok && d.Now().Sub(f.at) <= freshFor
}

// withFresh returns caps with this machine's recent submit-time detections laid over them.
func (d *Daemon) withFresh(caps map[string]string) map[string]string {
	now := d.Now()
	var out map[string]string
	for name, f := range d.fresh {
		if now.Sub(f.at) > freshFor {
			continue
		}
		if v, ok := caps[name]; ok == f.present && v == f.version {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(caps)+1)
			for k, v := range caps {
				out[k] = v
			}
		}
		if f.present {
			out[name] = f.version
		} else {
			delete(out, name)
		}
	}
	if out == nil {
		return caps
	}
	return out
}

// nodeCapsLocked returns what a node reports it has (this machine's fresh detections included), and whether it
// has reported at all.
func (d *Daemon) nodeCapsLocked(node string) (map[string]string, bool) {
	for _, n := range d.nodesLocked() {
		if n.id == node {
			return n.info.Caps, n.info.CapsKnown || len(n.info.Caps) > 0
		}
	}
	return nil, false
}

// toolsChangedLocked compares the tool versions a finished job ran with to what its node has now: "go 1.23.1 →
// 1.23.2, python3 3.12.1 → (gone)". "" when nothing changed, or when the node is unknown or has not reported.
func (d *Daemon) toolsChangedLocked(j *model.Job, here map[string]string, present map[string]bool) string {
	if len(j.Tools) == 0 {
		return "" // an older job, or one that needs no versioned tool: reused as before
	}
	caps, known := d.nodeCapsLocked(j.Node)
	if j.Node == d.NodeID && len(present) > 0 {
		// This submit just looked the tools up in its own PATH: that is what a rerun here would use.
		merged := map[string]string{}
		for k, v := range caps {
			merged[k] = v
		}
		for name, ok := range present {
			if ok {
				merged[name] = here[name]
			} else {
				delete(merged, name)
			}
		}
		caps, known = merged, true
	}
	if !known {
		return ""
	}
	names := make([]string, 0, len(j.Tools))
	for n := range j.Tools {
		names = append(names, n)
	}
	sort.Strings(names)
	var diffs []string
	for _, n := range names {
		now, ok := caps[n]
		switch {
		case !ok:
			diffs = append(diffs, fmt.Sprintf("%s %s → (gone)", n, j.Tools[n]))
		case now != "" && now != j.Tools[n]:
			diffs = append(diffs, fmt.Sprintf("%s %s → %s", n, j.Tools[n], now))
		}
	}
	return strings.Join(diffs, ", ")
}
