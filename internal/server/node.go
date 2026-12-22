package server

// The daemon is split into a coordinator and nodes (PLAN phase 4, step 1). The coordinator owns the queue,
// scheduling, locks, pools and job records. A node runs jobs: it writes a job's spec, launches its supervisor,
// watches the supervisor's status file and lock, writes cancel markers, and cleans up after a supervisor that
// died. The two talk through one call, Sync: the node reports on the jobs it holds and gets back what to start,
// what to cancel and which jobs it holds. Every Sync renews the node's lease; a node that stops syncing for
// LeaseSec loses its running jobs (orphaned), exactly as a vanished supervisor does today.
//
// A node either shares the coordinator's home (the daemon's in-process node, `daleq node` on the same machine) or
// has its own (a node on another machine). Each home has an id (store.Paths.HomeID); when they differ, the node
// ships what the coordinator would otherwise read from disk: output in chunks by logical offset (the coordinator
// keeps a mirror of each log under the same cap, so offsets stay identical), and the plugin result with the
// outcome. The outcome is reported only once the coordinator's mirror has caught up with the whole log.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mr-wheelkers/daleq/internal/awake"
	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/buildout"
	"github.com/mr-wheelkers/daleq/internal/capability"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/pack"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/snapshot"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
)

// NodeInfo is what a node tells the coordinator about itself on every sync.
type NodeInfo struct {
	ID        string `json:"id"`
	Hostname  string `json:"hostname,omitempty"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	CPUBudget int    `json:"cpu_budget,omitempty"`
	IOSlots   int    `json:"io_slots,omitempty"`
	Version   string `json:"version,omitempty"`
	Home      string `json:"home,omitempty"` // the node's home id: equal to the coordinator's = shared files

	Caps      map[string]string `json:"caps,omitempty"`       // capability → version (capability.Detect)
	CapsKnown bool              `json:"caps_known,omitempty"` // detection has run (until then, needs wait)
	MemoryMB  int               `json:"memory_mb,omitempty"`
	FreeMB    int               `json:"free_mb,omitempty"` // memory free right now (0 = not measured)
	Tags      []string          `json:"tags,omitempty"`
	Pools     []NodePool        `json:"pools,omitempty"` // the node's plugin pools, with its own plugin config
	// Access learned from real use: "git:host/path" → whether the last fetch from that remote worked here.
	Access map[string]bool `json:"access,omitempty"`
	// Awake is whether the node keeps its machine awake (a node on a machine of its own).
	Awake *model.AwakeStatus `json:"awake,omitempty"`
}

// NodePool is a pool a node's plugins provide.
type NodePool struct {
	Name   string   `json:"name"`
	Plugin string   `json:"plugin"`
	Size   int      `json:"size"`
	IDs    []string `json:"ids,omitempty"`
	// Group and GroupMax: see plugin.PoolSpec.
	Group    string `json:"group,omitempty"`
	GroupMax int    `json:"group_max,omitempty"`
}

// Launch is a node's answer to a start order.
type Launch struct {
	PID int    `json:"pid,omitempty"`
	Err string `json:"error,omitempty"`
}

// NodeReport is a node's news about one job it holds.
type NodeReport struct {
	ID       string        `json:"id"`
	Launch   *Launch       `json:"launch,omitempty"`   // the supervisor was started (or could not be)
	Status   *model.Status `json:"status,omitempty"`   // the supervisor's status file
	Orphaned bool          `json:"orphaned,omitempty"` // the supervisor died without an outcome; leftovers killed
	// NeverStarted, with Orphaned: the node has no trace of the job (its start order was lost, say to a coordinator
	// restart right after it was sent), so it never ran here.
	NeverStarted bool `json:"never_started,omitempty"`
	// Own-home nodes only:
	Log    []LogPiece      `json:"log,omitempty"`    // output from the coordinator's mirror offset on
	Result json.RawMessage `json:"result,omitempty"` // result.json, with the outcome
	// Outputs the job declared, packed and stored as blobs, with a successful outcome.
	Outputs map[string]model.Output `json:"outputs,omitempty"`
}

// LogPiece is a run of a job's output at a logical offset, or (Gap > 0) a range the node's log cap dropped.
type LogPiece struct {
	Offset int64  `json:"offset"`
	Data   []byte `json:"data,omitempty"`
	Gap    int64  `json:"gap,omitempty"`
	// When the node wrote Data, from its time index (store.LogStamp); At 0 = the node has none for this job.
	At    int64 `json:"at,omitempty"`
	Width int64 `json:"width,omitempty"`
}

// SyncRequest is one node sync.
type SyncRequest struct {
	Node    NodeInfo     `json:"node"`
	Reports []NodeReport `json:"reports,omitempty"`
	// Running lists the jobs this node runs, from its own job directories: a coordinator that has just taken
	// over (or rebuilt its state) adopts them.
	Running []RunningJob `json:"running,omitempty"`
	// Update is the node's news about the last update order it got (update.go).
	Update *UpdateReport `json:"update,omitempty"`
}

// RunningJob is a job a node runs, as it knows it.
type RunningJob struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"started_at"`
	Cmd       string    `json:"cmd,omitempty"`
	Cwd       string    `json:"cwd,omitempty"`
}

// Promote hands the coordinator role to the node that gets it: the state to start from, and where to listen.
type Promote struct {
	Blob      string `json:"blob"`
	Advertise string `json:"advertise"`
}

// StartOrder tells a node to run a job.
type StartOrder struct {
	ID   string          `json:"id"`
	Spec supervisor.Spec `json:"spec"`
	// Snapshot of the job's source; a node on another machine than OriginHost checks it out and runs there.
	Snapshot   *model.Snapshot `json:"snapshot,omitempty"`
	OriginHost string          `json:"origin_host,omitempty"`
	OriginOS   string          `json:"origin_os,omitempty"`
	Inputs     []StageInput    `json:"inputs,omitempty"`     // other jobs' outputs, unpacked into the cwd first
	KeepAwake  bool            `json:"keep_awake,omitempty"` // the node holds its machine awake while it runs
}

// Held is a job a node holds a lease on.
type Held struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"started_at"`
	LogOffset int64     `json:"log_offset,omitempty"` // own-home nodes: the size of the coordinator's mirror
}

// SyncResponse is the coordinator's answer.
type SyncResponse struct {
	Start          []StartOrder `json:"start,omitempty"`
	Cancel         []string     `json:"cancel,omitempty"`
	Held           []Held       `json:"held,omitempty"`
	LeaseSec       int          `json:"lease_sec"`
	OrphanGraceSec int          `json:"orphan_grace_sec"`
	Home           string       `json:"home,omitempty"`        // the coordinator's home id
	RetainDays     int          `json:"retain_days,omitempty"` // own-home nodes prune finished job dirs after this
	// Moving the coordinator (PLAN phase 4, step 5).
	Redirect string   `json:"redirect,omitempty"` // the coordinator is now at this address
	Promote  *Promote `json:"promote,omitempty"`  // this node becomes the coordinator
	State    string   `json:"state,omitempty"`    // blob: the latest state snapshot, kept by nodes for --force
	Peers    []string `json:"peers,omitempty"`    // where a coordinator of this cluster may be found
	// Inventory asks the node to list the jobs it runs (SyncRequest.Running) in its next sync: it is new to
	// this coordinator or came back after its lease lapsed.
	Inventory bool `json:"inventory,omitempty"`
	// Update tells the node to install a release (the user agreed to it on the coordinator: update.go).
	Update *UpdateOrder `json:"update,omitempty"`
}

// NodeView is a node as `daleq nodes` shows it.
type NodeView struct {
	NodeInfo
	LastSync time.Time `json:"last_sync"`
	Running  int       `json:"running"`
	Lost     bool      `json:"lost,omitempty"` // its lease lapsed
	// Update is the node's last news about an update order.
	Update *UpdateReport `json:"update,omitempty"`
}

type nodeState struct {
	info     NodeInfo
	lastSync time.Time
	lost     bool
	update   *UpdateReport
}

// LocalNodeID names this machine's node.
func LocalNodeID() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "local"
	}
	h = strings.ToLower(h)
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

// LocalNodeInfo describes this machine with the daemon's budgets.
func (d *Daemon) LocalNodeInfo() NodeInfo {
	host, _ := os.Hostname()
	return NodeInfo{ID: d.NodeID, Hostname: host, OS: runtime.GOOS, Arch: runtime.GOARCH,
		CPUBudget: d.Config.CPUBudget, IOSlots: d.Config.IOSlots, Version: Version, Home: d.homeID, Tags: d.Config.Tags}
}

// Sync is the coordinator's side of a node sync.
func (d *Daemon) Sync(req SyncRequest) SyncResponse {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.Now()
	id := req.Node.ID
	if d.move != nil && d.move.done {
		// The role moved on: every node goes to the new coordinator, which has the state.
		return SyncResponse{LeaseSec: d.Config.LeaseSec, OrphanGraceSec: d.Config.OrphanGraceSec, Home: d.homeID,
			Redirect: d.move.advertise}
	}
	n := d.nodes[id]
	back := n == nil // a node new to this coordinator, or back after its lease lapsed, lists what it runs
	if n == nil {
		n = &nodeState{}
		d.nodes[id] = n
		d.Logf("node %s joined (%s/%s)", id, req.Node.OS, req.Node.Arch)
	} else if n.lost {
		d.Logf("node %s is back", id)
		back = true
	}
	// Leases run on the wall clock: they measure whether a node is still there, not scheduling time.
	n.info, n.lastSync, n.lost = req.Node, time.Now(), false
	if req.Update != nil {
		n.update = req.Update
	}
	if req.Node.Pools != nil {
		d.syncNodePoolsLocked(id, req.Node.Pools)
	}

	own := req.Node.Home != "" && req.Node.Home != d.homeID // no id: a node from before homes had ids, sharing ours
	stop := d.adoptLocked(id, req.Running, now)
	for _, r := range req.Reports {
		if !model.ValidID(r.ID) {
			continue
		}
		j := d.jobs[r.ID]
		if j == nil || j.Node != id || (j.State != model.Running && j.State != model.Ready) {
			continue // a late report for a lease this node no longer holds: information only
		}
		if len(r.Outputs) > 0 {
			j.Outputs = r.Outputs
		}
		if own {
			d.mirrorLocked(j.ID, r.Log)
			if len(r.Result) > 0 {
				if err := store.WriteFileAtomic(d.Paths.Result(j.ID), r.Result); err != nil {
					d.Logf("job %s: keep result: %v", j.ID, err)
				}
			}
		}
		d.applyReportLocked(j, r, now)
	}
	d.scheduleLocked()

	res := SyncResponse{LeaseSec: d.Config.LeaseSec, OrphanGraceSec: d.Config.OrphanGraceSec, Home: d.homeID,
		RetainDays: d.Config.RetainDays, State: d.stateBlob, Peers: d.peersLocked()}
	if d.move != nil && d.move.target == id && d.move.blob != "" {
		res.Promote = &Promote{Blob: d.move.blob, Advertise: d.move.advertise}
	}
	res.Update = d.updateForLocked(req.Node)
	res.Cancel = append(res.Cancel, stop...)
	res.Inventory = back && len(req.Running) == 0
	for jid, o := range d.starts {
		if j := d.jobs[jid]; j != nil && j.Node == id {
			res.Start = append(res.Start, o)
			delete(d.starts, jid) // sent once: a lost answer ends as an orphan after the grace period
		}
	}
	for _, j := range d.jobs {
		if j.Node != id || (j.State != model.Running && j.State != model.Ready) {
			continue
		}
		h := Held{ID: j.ID, StartedAt: *j.StartedAt}
		if own {
			h.LogOffset = d.mirrorSizeLocked(j.ID)
		}
		res.Held = append(res.Held, h)
		if j.CancelRequested && !d.cancelSent[j.ID] {
			res.Cancel = append(res.Cancel, j.ID)
			d.cancelSent[j.ID] = true
		}
	}
	sort.Slice(res.Start, func(a, b int) bool { return res.Start[a].ID < res.Start[b].ID })
	sort.Slice(res.Held, func(a, b int) bool { return res.Held[a].ID < res.Held[b].ID })
	return res
}

// applyReportLocked folds a node's report on a job into the job.
func (d *Daemon) applyReportLocked(j *model.Job, r NodeReport, now time.Time) {
	if l := r.Launch; l != nil {
		if l.Err != "" {
			if j.CancelRequested {
				d.finishLocked(j, now, model.Cancelled, nil, "cancelled before its command started")
				return
			}
			d.finishLocked(j, now, model.Failed, nil, "could not start supervisor: "+l.Err)
			return
		}
		j.SupervisorPID = l.PID
		j.AddEvent(now, "started on %s (supervisor %d)", j.Node, l.PID)
		d.saveLocked(j)
		d.notifyLocked()
	}
	if st := r.Status; st != nil {
		d.live[j.ID] = &liveInfo{lastOutput: st.LastOutputAt, phase: st.Phase, progress: st.Progress}
		if st.PeakMemoryMB > j.PeakMemoryMB {
			j.PeakMemoryMB = st.PeakMemoryMB // saved with the job's next change, at the latest when it ends
		}
		if st.State.Terminal() {
			reason := st.KillReason
			if st.Error != "" {
				reason = st.Error
			}
			state := st.State
			if j.CancelRequested && state != model.Succeeded {
				state = model.Cancelled
			}
			if st.ReadyAt != nil && j.ReadyAt == nil {
				j.ReadyAt, j.ReadyBy = st.ReadyAt, st.ReadyBy
			}
			// A job that ended while the coordinator was away keeps the node's end time, not the time the
			// coordinator heard of it; a node clock off past the job's start or into the future is not trusted.
			ended := now
			if f := st.FinishedAt; f != nil && f.Before(now) && (j.StartedAt == nil || f.After(*j.StartedAt)) {
				ended = *f
			}
			d.finishLocked(j, ended, state, st.ExitCode, reason)
			delete(d.live, j.ID)
			return
		}
		if st.State == model.Ready && j.State != model.Ready {
			j.State, j.ReadyAt, j.ReadyBy = model.Ready, st.ReadyAt, st.ReadyBy
			j.AddEvent(now, "ready (%s)", model.ReadyNote(st.ReadyBy))
			d.saveLocked(j)
			d.notifyLocked()
		}
	}
	if r.Orphaned {
		delete(d.live, j.ID)
		if r.NeverStarted && j.SupervisorPID == 0 && len(j.Slots) == 0 && j.Request.HealSlot == nil && !j.CancelRequested {
			// It never ran: the start order went astray. Run it again rather than give up on it.
			delete(d.starts, j.ID)
			node := j.Node
			j.State, j.StartedAt, j.Node = model.Queued, nil, ""
			j.AddEvent(now, "node %s never got its start order; queued again", node)
			d.saveLocked(j)
			d.notifyLocked()
			return
		}
		d.finishLocked(j, now, model.Orphaned, nil, "supervisor gone without an outcome")
	}
}

// mirrorLocked appends an own-home node's output to the coordinator's copy of the log. Pieces must continue
// exactly where the mirror ends; anything else (a resend after a lost answer) is ignored, and the node resends
// from the offset it gets back in Held.
func (d *Daemon) mirrorLocked(id string, pieces []LogPiece) {
	if len(pieces) == 0 {
		return
	}
	w := d.mirrors[id]
	if w == nil {
		var capBytes int64
		if d.Config.MaxLogMB > 0 {
			capBytes = int64(d.Config.MaxLogMB) << 20
		}
		var err error
		if w, err = store.OpenMirror(d.Paths, id, capBytes); err != nil {
			d.Logf("job %s: open log mirror: %v", id, err)
			return
		}
		d.mirrors[id] = w
	}
	for _, p := range pieces {
		if p.Offset != w.Size() {
			return
		}
		if p.Gap > 0 {
			w.Skip(p.Gap)
			continue
		}
		w.Stamp(p.At, p.Width)
		if _, err := w.Write(p.Data); err != nil {
			d.Logf("job %s: write log mirror: %v", id, err)
			return
		}
	}
}

func (d *Daemon) mirrorSizeLocked(id string) int64 {
	if w := d.mirrors[id]; w != nil {
		return w.Size()
	}
	return d.Paths.LogSize(id)
}

// closeMirrorLocked closes a finished job's log mirror.
func (d *Daemon) closeMirrorLocked(id string) {
	if w := d.mirrors[id]; w != nil {
		w.Close()
		delete(d.mirrors, id)
	}
}

// stallAfter is how long the coordinator's own loop may be late before the time it missed stops counting against
// the nodes' leases.
const stallAfter = 5 * time.Second

// forgiveStallLocked gives every node back the time this coordinator was not looking: its machine slept, or its
// own jobs left the daemon no CPU. A node that could not be heard in that time did not go quiet. wall is the wall
// clock, as leases are.
func (d *Daemon) forgiveStallLocked(wall time.Time) {
	last := d.lastPoll
	d.lastPoll = wall
	if last.IsZero() {
		return
	}
	gap := wall.Sub(last)
	if gap < stallAfter {
		return
	}
	// What a node needs to be heard again after the stall: its next try may be a quarter of a lease away.
	gap += time.Duration(d.Config.LeaseSec) * time.Second / 2
	for _, n := range d.nodes {
		if !n.lost {
			if n.lastSync = n.lastSync.Add(gap); n.lastSync.After(wall) {
				n.lastSync = wall
			}
		}
	}
	d.Logf("this coordinator did not run for %s (asleep, or starved of CPU): that time does not count against the nodes' leases",
		wall.Sub(last).Round(time.Second))
}

// expireLeasesLocked marks the nodes that stopped syncing as lost, and orphans their running jobs once they stayed
// lost for LostGraceSec more. Between the two the jobs stay running in the records: a node that cannot reach the
// coordinator keeps running them, and reports them when it is back. The in-process node never expires: it lives
// and dies with the daemon.
func (d *Daemon) expireLeasesLocked(now time.Time) {
	lease := time.Duration(d.Config.LeaseSec) * time.Second
	grace := time.Duration(max(d.Config.LostGraceSec, 0)) * time.Second
	for id, n := range d.nodes {
		quiet := time.Since(n.lastSync)
		if quiet < lease || (id == d.NodeID && !d.Config.NoLocalNode) {
			continue
		}
		if !n.lost {
			n.lost = true
			d.Logf("node %s stopped syncing; its lease lapsed", id)
			if grace > 0 {
				until := time.Now().Add(lease + grace - quiet).Local().Format("15:04:05")
				for _, j := range d.jobs {
					if j.Node == id && (j.State == model.Running || j.State == model.Ready) {
						j.AddEvent(now, "node %s stopped reporting: the job may still run there; orphaned at %s unless the node reports", id, until)
						l := d.live[j.ID]
						if l == nil {
							l = &liveInfo{}
							d.live[j.ID] = l
						}
						l.phase = "node " + id + " is not reporting (waiting for it until " + until + ")"
						d.saveLocked(j)
					}
				}
				d.notifyLocked()
			}
		}
		if quiet < lease+grace {
			continue
		}
		for _, j := range d.jobs {
			if j.Node == id && (j.State == model.Running || j.State == model.Ready) {
				j.LeaseLapsed = true
				d.finishLocked(j, now, model.Orphaned, nil, "node "+id+" stopped reporting (lease expired)")
				delete(d.live, j.ID)
			}
		}
	}
}

// readoptLocked says whether a job this coordinator orphaned, because its node was lost, goes back to running now
// that the node reports it still runs. Not when anything happened since that the job running on would break: it
// was cancelled, it held a pool slot or a lock (given away since), its callback went out, or the same work was
// submitted again.
func (d *Daemon) readoptLocked(j *model.Job, node string) bool {
	if j.State != model.Orphaned || !j.LeaseLapsed || j.Node != node || j.CancelRequested || j.StartedAt == nil ||
		len(j.Slots) > 0 || j.Request.HealSlot != nil || len(j.Request.Locks) > 0 {
		return false
	}
	if n := j.Notify; n != nil && (n.DoneAt != nil || n.GaveUp || d.notifying[j.ID]) {
		return false
	}
	for _, o := range d.jobs {
		if o != j && o.Key == j.Key && o.Seq > j.Seq {
			return false
		}
	}
	return true
}

// Nodes lists the nodes that have synced.
func (d *Daemon) Nodes() []NodeView {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []NodeView
	for id, n := range d.nodes {
		v := NodeView{NodeInfo: n.info, LastSync: n.lastSync, Lost: n.lost, Update: n.update}
		for _, j := range d.jobs {
			if j.Node == id && j.State.Active() && j.State != model.Queued {
				v.Running++
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// Coordinator is what a node syncs with: the daemon itself in-process, or a client over the socket or HTTPS.
type Coordinator interface {
	Sync(SyncRequest) (SyncResponse, error)
	// Blob opens a blob from the coordinator's store (snapshot patches and bundles, pipeline inputs).
	Blob(sha string) (io.ReadCloser, error)
	// PutBlob hands the coordinator a blob from the node's store (pipeline outputs).
	PutBlob(store blob.Store, sha string) error
}

// direct is the in-process coordinator.
type direct struct{ d *Daemon }

func (c direct) Sync(r SyncRequest) (SyncResponse, error) { return c.d.Sync(r), nil }
func (c direct) Blob(sha string) (io.ReadCloser, error) {
	return blob.In(c.d.Paths.Root).Open(sha)
}
func (c direct) PutBlob(store blob.Store, sha string) error {
	return CopyBlob(store, blob.In(c.d.Paths.Root), sha)
}

// CopyBlob copies a blob between stores (nothing to do when they are the same).
func CopyBlob(from, to blob.Store, sha string) error {
	if from.Root == to.Root || to.Has(sha) {
		return nil
	}
	f, err := from.Open(sha)
	if err != nil {
		return err
	}
	defer f.Close()
	_, _, err = to.Put(f, sha)
	return err
}

// NodeAgent runs jobs for a coordinator on this machine.
type NodeAgent struct {
	Paths  store.Paths
	Info   NodeInfo
	Launch Launcher
	// Signal optionally nudges a supervisor to cancel (it also polls its cancel file).
	Signal func(pid int)
	Coord  Coordinator
	Every  time.Duration
	// MaxBackoff caps the wait between syncs while they fail: it starts at Every and doubles (0 = 30s). While the
	// node's lease may still be saved, it stays under a quarter of it.
	MaxBackoff time.Duration
	// Wake, if set, returns a channel closed when the coordinator has news (in-process only).
	Wake func() <-chan struct{}
	Logf func(format string, args ...any)
	// Detect runs capability and memory detection now and every 30 minutes (off in tests).
	Detect bool
	// PluginConfig is this node's plugin settings: its pools, and what its plugin jobs and heals run with.
	PluginConfig map[string]json.RawMessage
	// ReportPools sends this node's plugin pools to the coordinator (a node on a machine of its own).
	ReportPools bool
	// Moving the coordinator: OnRedirect is told the new address, OnPromote that this node takes the role (it
	// returns once it has the state, and the agent stops), OnState the latest state snapshot, OnPeers where a
	// coordinator may be found, and OnSyncFailing how long syncs have been failing.
	OnRedirect    func(addr string)
	OnPromote     func(p Promote) error
	OnState       func(sha string)
	OnPeers       func(addrs []string)
	OnSyncFailing func(since time.Duration)
	// Update is handed an update order from the coordinator (a node on a machine of its own; nil: orders are
	// ignored), and UpdateReport gives the news about the last one for the next sync.
	Update       func(o UpdateOrder)
	UpdateReport func() *UpdateReport
	// Builds are the limits on the build folders of jobs from other machines (zero: none is removed).
	Builds     buildout.Limits
	lastBuilds time.Time
	cleaning   atomic.Bool
	// Promoted is closed when this node became the coordinator.
	Promoted chan struct{}
	// Awake holds this machine awake while the node runs jobs that count (nil = never: the coordinator's own node,
	// whose daemon holds for it). AwakeMode and AwakeMaxHours are the machine's keep_awake settings.
	Awake         awake.Holder
	AwakeMode     string
	AwakeMaxHours int
	awake         awakeState
	awakeJobs     map[string]bool // jobs started here that count
	cancelMu      sync.Mutex
	cancelReq     map[string]bool               // jobs the coordinator cancelled: a start still under way keeps their cancel file
	checkouts     map[string]context.CancelFunc // stops a job's checkout; guarded by cancelMu
	checkoutsWG   sync.WaitGroup

	failingSince  time.Time
	lease         time.Duration // the coordinator's lease_sec, from its last answer
	failures      int           // syncs failed in a row
	failKey       string        // the last failure logged, digits left out (ports, addresses)
	failLogged    time.Time     // when a failure was last logged
	removed       bool          // the coordinator refused this node's certificate: it was removed from the cluster
	lastInventory time.Time
	lastState     string

	detected    chan nodeCaps
	lastDetect  time.Time
	lastFree    time.Time            // when free memory was last measured
	learned     chan learned         // access found out by checkouts
	fetchFailed map[string]time.Time // when a fetch from a remote last failed here
	packing     map[string]bool      // packing declared outputs of a job that succeeded
	packedCh    chan packDone
	packed      map[string]packDone
	preparing   map[string]bool            // checking out a snapshot before launch
	prepared    chan NodeReport            // launches that finished preparing
	worktrees   map[string]*model.Snapshot // jobs running in a snapshot checkout here

	held      []Held
	own       bool // this node has its own home: ship output and results
	more      bool // output is still waiting to be shipped: sync again right away
	lastPrune time.Time
	retain    time.Duration
	savedHeld string       // what held.json holds, to write it only when it changes
	pending   []NodeReport // launch results not yet reported
	pids      map[string]int
	grace     time.Duration
	reported  map[string]bool // terminal or orphaned outcome sent
}

// Run syncs until stop is closed.
func (a *NodeAgent) Run(stop <-chan struct{}) {
	defer a.stopCheckouts()
	if a.pids == nil {
		a.pids, a.reported = map[string]int{}, map[string]bool{}
	}
	if a.Logf == nil {
		a.Logf = func(string, ...any) {}
	}
	for {
		started := a.SyncOnce()
		if a.failures == 0 && (started || a.more) { // tell the coordinator about launches, and ship pending output, right away
			continue
		}
		var wake <-chan struct{}
		if a.Wake != nil {
			wake = a.Wake()
		}
		every := a.wait()
		select {
		case <-stop:
			return
		case <-time.After(every):
		case <-wake:
		}
	}
}

// syncLogEvery is how often a sync that keeps failing the same way is logged again.
const syncLogEvery = 10 * time.Minute

// wait is how long Run waits before the next sync: Every while syncs work, then doubling with each failure in a
// row up to MaxBackoff, so a coordinator out of reach is not hammered (nor the log filled) twice a second. Until
// the lease has lapsed the pause stays under a quarter of it: a short blip must not cost the running jobs.
func (a *NodeAgent) wait() time.Duration {
	if a.removed {
		return time.Minute // a removed node only checks now and then whether it was let back in
	}
	every := a.Every
	if a.failures == 0 {
		return every
	}
	limit := a.MaxBackoff
	if limit <= 0 {
		limit = 30 * time.Second
	}
	lease := a.lease
	if lease <= 0 {
		lease = 30 * time.Second // lease_sec's default
	}
	if time.Since(a.failingSince) < lease {
		limit = min(limit, lease/4)
	}
	if every <= 0 || every >= limit {
		return max(every, limit)
	}
	for i := 1; i < a.failures && every < limit; i++ {
		every *= 2
	}
	return min(every, limit)
}

// noteSyncFailure logs a failed sync: the first one, one that fails differently, and then every syncLogEvery.
func (a *NodeAgent) noteSyncFailure(err error) {
	a.failures++
	key := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return -1
		}
		return r
	}, err.Error())
	now := time.Now()
	switch {
	case key != a.failKey:
		a.Logf("node %s: sync failed: %v", a.Info.ID, err)
	case now.Sub(a.failLogged) >= syncLogEvery:
		a.Logf("node %s: sync failed: %v (still, after %d attempts since %s; retrying every %s)", a.Info.ID, err,
			a.failures, a.failingSince.Local().Format("Jan 2 15:04:05"), a.wait())
	default:
		return
	}
	a.failKey, a.failLogged = key, now
}

// noteSyncWorks logs the first sync that works after failures.
func (a *NodeAgent) noteSyncWorks() {
	if a.failures > 0 && !a.failingSince.IsZero() {
		a.Logf("node %s: sync works again, after %d failed attempts over %s", a.Info.ID, a.failures,
			time.Since(a.failingSince).Round(time.Second))
	}
	a.failures, a.failKey, a.failLogged = 0, "", time.Time{}
}

// SyncOnce reports, syncs and acts on the answer; it says whether it started any job.
func (a *NodeAgent) SyncOnce() bool {
	if a.pids == nil {
		a.pids, a.reported = map[string]int{}, map[string]bool{}
	}
	if a.Logf == nil {
		a.Logf = func(string, ...any) {}
	}
	if a.Info.Home == "" {
		a.Info.Home = a.Paths.HomeID()
	}
	a.refreshInfo()
	a.cleanBuilds()
	a.collectPrepared()
	a.collectPacked()
	a.collectLearned()
	reports := append(a.pending, a.observe()...)
	a.pending = nil
	req := SyncRequest{Node: a.Info, Reports: reports}
	if a.UpdateReport != nil {
		req.Update = a.UpdateReport()
	}
	if time.Since(a.lastInventory) > 30*time.Second {
		a.lastInventory = time.Now()
		req.Running = a.inventory()
	}
	res, err := a.Coord.Sync(req)
	if err != nil {
		if a.failingSince.IsZero() {
			a.failingSince = time.Now()
		}
		if a.OnSyncFailing != nil {
			a.OnSyncFailing(time.Since(a.failingSince))
		}
		var coded interface{ ErrorCode() string }
		if errors.As(err, &coded) && coded.ErrorCode() == "removed" {
			if !a.removed {
				a.removed = true
				n := StopLocalJobs(a.Paths)
				a.cancelCheckouts()
				_ = os.Remove(cluster.StateFile(a.Paths)) // other jobs' records are no business of a removed node
				a.Logf("node %s was removed from the cluster: stopped %d job(s) it ran and dropped the cluster state; "+
					"`daleq cluster leave` makes this machine a single-machine daleq again", a.Info.ID, n)
			}
			return false
		}
		a.noteSyncFailure(err)
		for _, r := range reports {
			if r.Launch != nil {
				a.pending = append(a.pending, r) // keep the launch news for the next try
			}
			delete(a.reported, r.ID)
		}
		a.pruneOffline()
		return false
	}
	a.noteSyncWorks()
	if res.LeaseSec > 0 {
		a.lease = time.Duration(res.LeaseSec) * time.Second
	}
	a.failingSince = time.Time{}
	a.removed = false
	if res.Inventory {
		a.lastInventory = time.Time{} // list what runs here in the next sync
	}
	if res.Redirect != "" {
		a.Logf("node %s: the coordinator moved to %s", a.Info.ID, res.Redirect)
		a.Retarget()
		for _, r := range reports {
			if r.Launch != nil {
				a.pending = append(a.pending, r)
			}
		}
		if a.OnRedirect != nil {
			a.OnRedirect(res.Redirect)
		}
		return false
	}
	if res.Promote != nil && a.OnPromote != nil {
		a.Logf("node %s: taking over as coordinator", a.Info.ID)
		if err := a.OnPromote(*res.Promote); err != nil {
			a.Logf("node %s: could not take over: %v", a.Info.ID, err)
		} else if a.Promoted != nil {
			close(a.Promoted)
			a.OnPromote = nil
		}
		return false
	}
	if res.State != "" && res.State != a.lastState && a.OnState != nil {
		a.lastState = res.State
		go a.OnState(res.State)
	}
	if len(res.Peers) > 0 && a.OnPeers != nil {
		a.OnPeers(res.Peers)
	}
	if res.Update != nil && a.Update != nil {
		a.Update(*res.Update)
	}
	a.held = res.Held
	a.keepAwake()
	a.grace = time.Duration(res.OrphanGraceSec) * time.Second
	a.own = res.Home != "" && res.Home != a.Info.Home
	a.retain = time.Duration(res.RetainDays) * 24 * time.Hour
	a.saveHeld(res.Start...)
	a.pruneDue(keepIDs(res.Held))
	keep := map[string]bool{}
	for _, h := range res.Held {
		keep[h.ID] = true
	}
	for id := range a.reported {
		if !keep[id] {
			delete(a.reported, id)
			delete(a.pids, id)
		}
	}
	for id := range a.worktrees {
		// A job that still runs keeps its checkout, also when the coordinator no longer counts it (it is told to
		// stop it): removing the directory under a live process breaks it in ways no one sees.
		if !keep[id] && !a.preparing[id] && !proc.LockHeld(a.Paths.SupervisorLock(id)) {
			snapshot.Remove(a.Paths.Root, id)                                              // the job is over: its checkout goes, the repository cache stays
			buildout.Done(buildout.ForProject(a.Paths, snapshot.Key(a.worktrees[id])), id) // and its build folder
			delete(a.worktrees, id)
		}
	}
	for _, id := range res.Cancel {
		if !model.ValidID(id) {
			continue
		}
		// The job may still be checking out or starting: its directory may not exist yet, and its start must keep
		// the cancel file, which its supervisor then finds at once.
		a.cancelMu.Lock()
		if a.cancelReq == nil {
			a.cancelReq = map[string]bool{}
		}
		a.cancelReq[id] = true
		if stop := a.checkouts[id]; stop != nil {
			stop() // no supervisor yet that would see the cancel file
		}
		a.cancelMu.Unlock()
		_ = os.MkdirAll(a.Paths.JobDir(id), 0o700)
		_ = os.WriteFile(a.Paths.Cancel(id), nil, 0o600)
		if a.Signal != nil && a.pids[id] > 0 {
			a.Signal(a.pids[id])
		}
	}
	started := false
	for _, o := range res.Start {
		if !model.ValidID(o.ID) {
			a.Logf("node %s: ignored a start order with a malformed job id %q", a.Info.ID, o.ID)
			continue
		}
		delete(a.reported, o.ID) // a job queued again after its first start order went astray starts afresh
		delete(a.pids, o.ID)
		if a.needsCheckout(o) || len(o.Inputs) > 0 {
			a.prepareAsync(o) // a checkout can take a while: never in the sync loop
			continue
		}
		a.pending = append(a.pending, NodeReport{ID: o.ID, Launch: a.start(o)})
		started = true
	}
	return started
}

type nodeCaps struct {
	caps map[string]string
	mem  int
}

// refreshInfo folds finished detection into the node's info and starts the next one when due. Detection runs
// commands (git --version, xcodebuild -version…), so it runs beside the sync loop, never in it.
func (a *NodeAgent) refreshInfo() {
	if a.ReportPools && a.Info.Pools == nil {
		a.Info.Pools = localPools(a.PluginConfig, a.Logf)
	}
	if !a.Detect {
		return
	}
	if time.Since(a.lastFree) >= 3*time.Second {
		a.lastFree = time.Now()
		a.Info.FreeMB = proc.FreeMemoryMB()
	}
	if a.detected == nil {
		a.detected = make(chan nodeCaps, 1)
	}
	select {
	case c := <-a.detected:
		a.Info.Caps, a.Info.CapsKnown = c.caps, true
		if c.mem > 0 {
			a.Info.MemoryMB = c.mem
		}
	default:
	}
	if a.lastDetect.IsZero() || time.Since(a.lastDetect) > 30*time.Minute {
		a.lastDetect = time.Now()
		go func() { a.detected <- nodeCaps{caps: capability.Detect(), mem: capability.MemoryMB()} }()
	}
}

// localPools asks this binary's plugins for their pools under the given plugin config.
func localPools(cfg map[string]json.RawMessage, logf func(string, ...any)) []NodePool {
	out := []NodePool{}
	for _, name := range plugin.Names() {
		p, _ := plugin.Get(name)
		specs, err := p.Pools(cfg[name])
		if err != nil {
			if logf != nil {
				logf("plugin %s: pools: %v", name, err)
			}
			continue
		}
		for _, sp := range specs {
			np := NodePool{Name: sp.Name, Plugin: name, Size: sp.Size, Group: sp.Group, GroupMax: sp.GroupMax}
			if len(sp.IDs) == sp.Size {
				np.IDs = sp.IDs
			}
			out = append(out, np)
		}
	}
	return out
}

// Retarget is called when this node starts talking to another coordinator: outcomes already reported go again
// (the new one may not have them) and the jobs it runs go with the next sync.
func (a *NodeAgent) Retarget() {
	a.reported = map[string]bool{}
	a.lastInventory = time.Time{}
	a.held = nil
}

// inventory lists the jobs this node runs, from its job directories: a spec here and a supervisor alive.
func (a *NodeAgent) inventory() []RunningJob {
	entries, err := os.ReadDir(a.Paths.Jobs())
	if err != nil {
		return nil
	}
	var out []RunningJob
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() {
			continue
		}
		var spec supervisor.Spec
		if store.ReadJSON(a.Paths.Spec(id), &spec) != nil {
			continue
		}
		st, ok, _ := a.Paths.ReadStatus(id)
		// A job launched a moment ago may not hold its supervisor lock yet: what this agent launched counts too.
		if (ok && st.State.Terminal()) || (!proc.LockHeld(a.Paths.SupervisorLock(id)) && !a.preparing[id] && a.pids[id] == 0) {
			continue
		}
		started := time.Now()
		if ok {
			started = st.StartedAt
		}
		out = append(out, RunningJob{ID: id, StartedAt: started, Cmd: spec.Cmd, Cwd: spec.Cwd})
	}
	return out
}

// StopLocalJobs asks every job still running in this home to stop (as a cancel does) and returns how many: a
// node that left or was removed from its cluster must not go on running work no coordinator counts.
func StopLocalJobs(p store.Paths) int {
	entries, err := os.ReadDir(p.Jobs())
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !model.ValidID(id) || !proc.LockHeld(p.SupervisorLock(id)) {
			continue
		}
		if st, ok, _ := p.ReadStatus(id); ok && st.State.Terminal() {
			continue
		}
		if os.WriteFile(p.Cancel(id), nil, 0o600) == nil {
			n++
		}
	}
	return n
}

// needsCheckout reports whether a job's files are on another machine, so it runs in a snapshot checkout.
func (a *NodeAgent) needsCheckout(o StartOrder) bool {
	if o.Snapshot == nil || o.OriginHost == "" {
		return false
	}
	return !a.onOrigin(o)
}

// onOrigin reports whether this node runs on the machine the job was submitted from (WSL and its Windows host are
// two machines: they share a hostname, not an OS).
func (a *NodeAgent) onOrigin(o StartOrder) bool {
	info := a.Info
	if info.Hostname == "" {
		info.Hostname, _ = os.Hostname()
	}
	if info.OS == "" {
		info.OS = runtime.GOOS
	}
	return sameMachine(info, o.OriginHost, o.OriginOS)
}

// checkoutLimit bounds preparing a job: its fetch, its checkout and its inputs.
const checkoutLimit = 30 * time.Minute

// beginCheckout returns the context a job is prepared under, which a cancel of the job ends, and what to call when
// it is prepared.
func (a *NodeAgent) beginCheckout(id string) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(context.Background(), checkoutLimit)
	a.cancelMu.Lock()
	defer a.cancelMu.Unlock()
	if a.checkouts == nil {
		a.checkouts = map[string]context.CancelFunc{}
	}
	a.checkouts[id] = cancel
	if a.cancelReq[id] {
		cancel()
	}
	a.checkoutsWG.Add(1)
	return ctx, func() {
		a.cancelMu.Lock()
		delete(a.checkouts, id)
		a.cancelMu.Unlock()
		cancel()
		a.checkoutsWG.Done()
	}
}

func (a *NodeAgent) cancelCheckouts() {
	a.cancelMu.Lock()
	defer a.cancelMu.Unlock()
	for _, stop := range a.checkouts {
		stop()
	}
}

// stopCheckouts ends the checkouts under way when the node stops: their git runs in process groups of its own and
// would go on without it, in the way of the next daemon's. It gives them a moment to go.
func (a *NodeAgent) stopCheckouts() {
	a.cancelCheckouts()
	gone := make(chan struct{})
	go func() { a.checkoutsWG.Wait(); close(gone) }()
	select {
	case <-gone:
	case <-time.After(3 * time.Second):
	}
}

// prepareAsync checks out a job's snapshot and then launches it, reporting "checking out" until then.
func (a *NodeAgent) prepareAsync(o StartOrder) {
	if a.preparing == nil {
		a.preparing, a.prepared, a.worktrees = map[string]bool{}, make(chan NodeReport, 64), map[string]*model.Snapshot{}
	}
	if a.learned == nil {
		a.learned = make(chan learned, 64)
	}
	if a.needsCheckout(o) {
		// A job from another machine builds only inside daleq's folder, which this node cleans up.
		build := buildout.ForProject(a.Paths, snapshot.Key(o.Snapshot))
		o.Spec.Env = buildout.Env(build, o.Spec.Env)
		cwd := filepath.Join(a.Paths.Root, "work", o.ID, filepath.FromSlash(o.Snapshot.Rel))
		if dir := buildout.Outside(a.Paths, o.Spec.Cmd, cwd, mergedEnv(o.Spec.Env)); dir != "" {
			a.pending = append(a.pending, NodeReport{ID: o.ID, Launch: &Launch{Err: buildout.Refusal(a.Paths, dir).Error()}})
			return
		}
		if err := buildout.Use(a.Paths, build, o.ID); err != nil {
			a.pending = append(a.pending, NodeReport{ID: o.ID, Launch: &Launch{Err: "build folder: " + err.Error()}})
			return
		}
		a.worktrees[o.ID] = o.Snapshot
	}
	a.preparing[o.ID] = true
	_ = os.MkdirAll(a.Paths.JobDir(o.ID), 0o700)
	ctx, prepared := a.beginCheckout(o.ID)
	go func() {
		defer prepared()
		logf := func(format string, args ...any) { a.noteJob(o.ID, format, args...) }
		if a.needsCheckout(o) {
			cwd, err := snapshot.Checkout(ctx, a.Paths.Root, o.ID, o.Snapshot, blob.In(a.Paths.Root), a.Coord.Blob, logf,
				func(remote string, ok bool) { a.learned <- learned{capability.GitAccessKey(remote), ok} })
			if err != nil {
				logf("checkout failed: %v", err)
				a.prepared <- NodeReport{ID: o.ID, Launch: &Launch{Err: "checkout: " + err.Error()}}
				return
			}
			o.Spec.Cwd = cwd
		}
		if err := a.stageInputs(o, logf); err != nil {
			logf("inputs: %v", err)
			a.prepared <- NodeReport{ID: o.ID, Launch: &Launch{Err: "inputs: " + err.Error()}}
			return
		}
		a.prepared <- NodeReport{ID: o.ID, Launch: a.start(o)}
	}()
}

// stageInputs unpacks a job's inputs into its working directory.
func (a *NodeAgent) stageInputs(o StartOrder, logf func(string, ...any)) error {
	cwd := o.Spec.Cwd
	if cwd == "" {
		cwd = a.Paths.Root
	}
	store := blob.In(a.Paths.Root)
	for _, in := range o.Inputs {
		if !store.Has(in.Blob) {
			rc, err := a.Coord.Blob(in.Blob)
			if err != nil {
				return fmt.Errorf("%s of %s: %w", in.Name, in.Job, err)
			}
			_, _, err = store.Put(rc, in.Blob)
			rc.Close()
			if err != nil {
				return fmt.Errorf("%s of %s: %w", in.Name, in.Job, err)
			}
		} else {
			store.Touch(in.Blob)
		}
		// The coordinator checked as; the node checks it again before use, and makes its directories without
		// passing through a symlink already in the cwd.
		dest, err := pack.MkdirInside(cwd, in.As)
		if err != nil {
			return fmt.Errorf("%s of %s: as: %w", in.Name, in.Job, err)
		}
		f, err := store.Open(in.Blob)
		if err != nil {
			return err
		}
		n, err := pack.Unpack(f, dest)
		f.Close()
		if err != nil {
			return fmt.Errorf("%s of %s: %w", in.Name, in.Job, err)
		}
		logf("input %s of %s: %d file(s) into %s", in.Name, in.Job, n, dest)
	}
	return nil
}

// collectPrepared turns finished checkouts into launch reports.
func (a *NodeAgent) collectPrepared() {
	for a.prepared != nil {
		select {
		case r := <-a.prepared:
			delete(a.preparing, r.ID)
			a.pending = append(a.pending, r)
		default:
			return
		}
	}
}

// noteJob writes a line of daleq's own into a job's output, before its supervisor starts.
func (a *NodeAgent) noteJob(id, format string, args ...any) {
	f, err := store.OpenLog(a.Paths, id, 0) // not the bare file: the line gets its time in the log's index
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "[daleq %s] %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

type learned struct {
	key string
	ok  bool
}

// fetchRetryAfter is how long a failed fetch keeps jobs that need the remote away from this node. A fetch fails
// for reasons that pass (a full disk, a lock another fetch holds, the network), and only a job sent here finds out
// that it works again.
const fetchRetryAfter = 10 * time.Minute

// collectLearned folds what checkouts found out about access into the node's info, and forgets a failed fetch
// after fetchRetryAfter.
func (a *NodeAgent) collectLearned() { a.collectLearnedAt(time.Now()) }

func (a *NodeAgent) collectLearnedAt(now time.Time) {
	for key, at := range a.fetchFailed {
		if now.Sub(at) >= fetchRetryAfter {
			delete(a.fetchFailed, key)
			delete(a.Info.Access, key)
		}
	}
	for a.learned != nil {
		select {
		case l := <-a.learned:
			if a.Info.Access == nil {
				a.Info.Access = map[string]bool{}
			}
			if a.fetchFailed == nil {
				a.fetchFailed = map[string]time.Time{}
			}
			a.Info.Access[l.key] = l.ok
			if l.ok {
				delete(a.fetchFailed, l.key)
			} else {
				a.fetchFailed[l.key] = now
			}
		default:
			return
		}
	}
}

func keepIDs(held []Held) map[string]bool {
	m := map[string]bool{}
	for _, h := range held {
		m[h.ID] = true
	}
	return m
}

// keepAwake holds this machine while the node runs jobs that count (a node on a machine of its own; the
// coordinator holds its own machine). Its state goes to the coordinator with the next sync.
func (a *NodeAgent) keepAwake() {
	if a.Awake == nil {
		return
	}
	var ids []string
	running := map[string]bool{}
	for _, h := range a.held {
		running[h.ID] = true
		if a.awakeJobs[h.ID] {
			ids = append(ids, h.ID)
		}
	}
	for id := range a.awakeJobs {
		if !running[id] {
			delete(a.awakeJobs, id)
		}
	}
	sort.Strings(ids)
	slept, capHit := a.awake.tick(a.Awake, awakeMode(a.AwakeMode), a.AwakeMaxHours, ids, time.Now())
	if slept != "" {
		a.Logf("node %s: this machine slept %s", a.Info.ID, slept)
	}
	if capHit {
		a.Logf("node %s: keep-awake released after %dh (keep_awake_max_hours)", a.Info.ID, a.AwakeMaxHours)
	}
	st := a.awake.status(a.Awake, awakeMode(a.AwakeMode), a.AwakeMaxHours)
	a.Info.Awake = &st
}

// ReleaseAwake lets the machine sleep again (the node is stopping).
func (a *NodeAgent) ReleaseAwake() { _ = a.awake.keeper.Set(false, "", time.Now()) }

func (a *NodeAgent) start(o StartOrder) *Launch {
	if o.KeepAwake && a.Awake != nil {
		if a.awakeJobs == nil {
			a.awakeJobs = map[string]bool{}
		}
		a.awakeJobs[o.ID] = true
	}
	if o.Spec.Cwd == "" {
		o.Spec.Cwd = a.Paths.Root // jobs with no directory of their own (heals) run in the node's home
	}
	if !a.onOrigin(o) {
		o.Spec.Path = "" // the submitter's PATH names its own machine's tools: here the job runs with this node's
	}
	if o.Spec.Plugin != "" && a.PluginConfig != nil {
		o.Spec.PluginConfig = a.PluginConfig[o.Spec.Plugin] // plugin jobs and heals run with this node's settings
	}
	if err := os.MkdirAll(a.Paths.JobDir(o.ID), 0o700); err != nil {
		return &Launch{Err: err.Error()}
	}
	os.Remove(a.Paths.Status(o.ID))
	a.cancelMu.Lock()
	cancelled := a.cancelReq[o.ID]
	a.cancelMu.Unlock()
	if !cancelled {
		os.Remove(a.Paths.Cancel(o.ID))
	}
	if err := store.WriteJSON(a.Paths.Spec(o.ID), o.Spec); err != nil {
		return &Launch{Err: "could not write spec: " + err.Error()}
	}
	pid, err := a.Launch(a.Paths, o.ID)
	if err != nil {
		return &Launch{Err: err.Error()}
	}
	a.pids[o.ID] = pid
	return &Launch{PID: pid}
}

// chunkMax bounds the output shipped per job per sync; syncs repeat at once while more is waiting.
const chunkMax = 1 << 20

// observe reads the supervisors of the held jobs. An own-home node also ships output from the coordinator's
// mirror offset, and holds back a job's outcome until the mirror has all of its output.
func (a *NodeAgent) observe() []NodeReport {
	var out []NodeReport
	now := time.Now()
	a.more = false
	for _, h := range a.held {
		if a.reported[h.ID] {
			continue
		}
		if a.preparing[h.ID] { // checking out: no supervisor yet, and that is fine
			st := model.Status{State: model.Running, Phase: "checking out", StartedAt: h.StartedAt}
			out = append(out, NodeReport{ID: h.ID, Status: &st})
			continue
		}
		r := NodeReport{ID: h.ID}
		// The status comes first: a job that ends after this read is reported on the next sync, while a status read
		// after shipping could be terminal with the job's last output not shipped.
		st, ok, _ := a.Paths.ReadStatus(h.ID)
		caughtUp := true
		if a.own {
			r.Log, caughtUp = a.shipLog(h)
			if !caughtUp {
				a.more = true
			}
		}
		if ok {
			if st.State.Terminal() && !caughtUp {
				st.State, st.ExitCode, st.FinishedAt = model.Running, nil, nil // the outcome waits for the output
				r.Status = &st
				out = append(out, r)
				continue
			}
			r.Status = &st
			if st.State.Terminal() {
				if !a.keepOutputs(h.ID, &st, &r) {
					hold := st
					hold.State, hold.ExitCode, hold.FinishedAt, hold.Phase = model.Running, nil, nil, "keeping outputs"
					r.Status = &hold
					out = append(out, r)
					continue
				}
				a.withResult(&r)
				out = append(out, r)
				a.reported[h.ID] = true
				continue
			}
		}
		if proc.LockHeld(a.Paths.SupervisorLock(h.ID)) || now.Sub(h.StartedAt) <= a.grace || !caughtUp {
			if r.Status != nil || len(r.Log) > 0 {
				out = append(out, r)
			}
			continue
		}
		// The supervisor is gone. One last look: it may have written its outcome just before exiting.
		if st, ok, _ := a.Paths.ReadStatus(h.ID); ok && st.State.Terminal() {
			// It ended after the status at the top was read, so output may have followed what was shipped above.
			// The next sync sees the outcome first and sends it with the rest.
			out = append(out, r)
			a.more = true
			continue
		} else {
			if ok && st.ChildPID > 0 && st.ChildStartedAt != nil && proc.GroupAlive(st.ChildPID) {
				// Nobody watches it any more; kill it only if that pid is still the process we started.
				if started, known := proc.StartTime(st.ChildPID); known && absDur(started.Sub(*st.ChildStartedAt)) < 5*time.Second {
					proc.Kill(st.ChildPID)
				}
			}
			r.Status, r.Orphaned = nil, true
			if _, err := os.Stat(a.Paths.Spec(h.ID)); errors.Is(err, os.ErrNotExist) && !ok {
				r.NeverStarted = true
			}
		}
		out = append(out, r)
		a.reported[h.ID] = true
	}
	return out
}

// shipLog reads output from the coordinator's mirror offset, up to chunkMax; caughtUp says nothing is left.
func (a *NodeAgent) shipLog(h Held) (pieces []LogPiece, caughtUp bool) {
	off, budget := h.LogOffset, int64(chunkMax)
	for budget > 0 {
		data, next, gap, err := a.Paths.ReadLogChunk(h.ID, off, budget)
		if err != nil || next <= off {
			break
		}
		if gap {
			pieces = append(pieces, LogPiece{Offset: off, Gap: next - off})
		} else {
			pieces = append(pieces, LogPiece{Offset: off, Data: data})
			budget -= int64(len(data))
		}
		off = next
	}
	return stampPieces(a.Paths, h.ID, pieces), off >= a.Paths.LogSize(h.ID)
}

func (a *NodeAgent) withResult(r *NodeReport) {
	if !a.own {
		return
	}
	if data, err := os.ReadFile(a.Paths.Result(r.ID)); err == nil && json.Valid(data) {
		r.Result = data
	}
}

// prune removes the job directories of an own-home node whose jobs finished more than RetainDays ago and that
// the coordinator no longer holds here. (On a shared home the coordinator prunes.)
func (a *NodeAgent) prune(held map[string]bool) {
	entries, err := os.ReadDir(a.Paths.Jobs())
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-a.retain)
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || held[id] {
			continue
		}
		st, ok, _ := a.Paths.ReadStatus(id)
		if !ok || !st.State.Terminal() || st.FinishedAt == nil || st.FinishedAt.After(cutoff) {
			continue
		}
		if proc.LockHeld(a.Paths.SupervisorLock(id)) {
			continue
		}
		os.RemoveAll(a.Paths.JobDir(id))
	}
	// The blobs here are copies: the coordinator has every snapshot and output that counts. Only a job being
	// checked out still reads its own.
	keep := map[string]bool{}
	for _, snap := range a.worktrees {
		for _, sha := range snap.Blobs() {
			keep[sha] = true
		}
	}
	blob.In(a.Paths.Root).GC(keep, a.retain)
}

// cleanBuilds removes old build folders once an hour, whether or not the coordinator answers. Measuring and
// removing gigabytes takes a while: it runs beside the sync loop.
func (a *NodeAgent) cleanBuilds() {
	if a.Builds == (buildout.Limits{}) || time.Since(a.lastBuilds) <= time.Hour || !a.cleaning.CompareAndSwap(false, true) {
		return
	}
	a.lastBuilds = time.Now()
	go func() {
		defer a.cleaning.Store(false)
		buildout.Clean(a.Paths, a.Builds, a.Logf)
	}()
}

// mergedEnv is the environment a job's command gets: the daemon's, with the job's own over it.
func mergedEnv(job map[string]string) map[string]string {
	env := buildout.EnvMap(os.Environ())
	for k, v := range job {
		env[k] = v
	}
	return env
}

// pruneDue prunes an own-home node once an hour.
func (a *NodeAgent) pruneDue(held map[string]bool) {
	if a.own && a.retain > 0 && time.Since(a.lastPrune) > time.Hour {
		a.lastPrune = time.Now()
		a.prune(held)
	}
}

// heldRecord is held.json: the jobs an own-home node last held, whose outcome the coordinator may not have yet,
// and the coordinator's retention. A node that restarts while its coordinator is down prunes by it.
type heldRecord struct {
	Jobs      []string `json:"jobs"`
	RetainSec int64    `json:"retain_sec"`
}

// saveHeld records the jobs the node holds, with those it is about to start.
func (a *NodeAgent) saveHeld(starting ...StartOrder) {
	if !a.own {
		return
	}
	ids := keepIDs(a.held)
	for _, o := range starting {
		ids[o.ID] = true
	}
	rec := heldRecord{Jobs: []string{}, RetainSec: int64(a.retain / time.Second)}
	for id := range ids {
		rec.Jobs = append(rec.Jobs, id)
	}
	sort.Strings(rec.Jobs)
	key := fmt.Sprint(rec)
	if key == a.savedHeld {
		return
	}
	if err := store.WriteJSON(a.Paths.Held(), rec); err != nil {
		// A stale record could let a job be pruned whose outcome was never sent: better none.
		_ = os.Remove(a.Paths.Held())
		a.Logf("node %s: held.json: %v", a.Info.ID, err)
		return
	}
	a.savedHeld = key
}

// pruneOffline prunes while the coordinator is out of reach, keeping every job it last held here.
func (a *NodeAgent) pruneOffline() {
	if time.Since(a.lastPrune) <= time.Hour {
		return
	}
	var rec heldRecord
	if store.ReadJSON(a.Paths.Held(), &rec) != nil || rec.RetainSec <= 0 {
		return
	}
	held := keepIDs(a.held)
	for _, id := range rec.Jobs {
		held[id] = true
	}
	a.own, a.retain = true, time.Duration(rec.RetainSec)*time.Second
	a.pruneDue(held)
}

type packDone struct {
	id      string
	outputs map[string]model.Output
	err     error
}

// keepOutputs packs the declared outputs of a job that succeeded and hands them to the coordinator, beside the
// sync loop. It reports whether the outcome can go out now (outputs kept, or none declared); a missing output
// turns the success into a failure with the reason.
func (a *NodeAgent) keepOutputs(id string, st *model.Status, r *NodeReport) bool {
	if st.State != model.Succeeded {
		return true
	}
	if res, ok := a.packed[id]; ok {
		delete(a.packed, id)
		if res.err != nil {
			st.State, st.KillReason = model.Failed, res.err.Error()
		} else {
			r.Outputs = res.outputs
		}
		return true
	}
	var spec supervisor.Spec
	if err := store.ReadJSON(a.Paths.Spec(id), &spec); err != nil || len(spec.Outputs) == 0 {
		return true
	}
	if a.packing == nil {
		a.packing, a.packedCh, a.packed = map[string]bool{}, make(chan packDone, 64), map[string]packDone{}
	}
	if a.packing[id] {
		return false
	}
	a.packing[id] = true
	go func() {
		outs, err := a.packOutputs(id, spec)
		a.packedCh <- packDone{id: id, outputs: outs, err: err}
	}()
	return false
}

func (a *NodeAgent) packOutputs(id string, spec supervisor.Spec) (map[string]model.Output, error) {
	st := blob.In(a.Paths.Root)
	if err := os.MkdirAll(st.Root, 0o700); err != nil {
		return nil, err
	}
	outs := map[string]model.Output{}
	for _, pattern := range spec.Outputs {
		tmp, err := os.CreateTemp(st.Root, ".out-*")
		if err != nil {
			return nil, err
		}
		files, err := pack.Pack(tmp, spec.Cwd, pattern)
		tmp.Close()
		if err != nil {
			os.Remove(tmp.Name())
			return nil, err
		}
		sha, size, err := st.PutFile(tmp.Name())
		os.Remove(tmp.Name())
		if err != nil {
			return nil, err
		}
		if err := a.Coord.PutBlob(st, sha); err != nil {
			return nil, fmt.Errorf("output %s: %w", pattern, err)
		}
		a.noteJob(id, "kept output %s: %d file(s), %d bytes", pattern, files, size)
		outs[pattern] = model.Output{Blob: sha, Size: size, Files: files}
	}
	return outs, nil
}

func (a *NodeAgent) collectPacked() {
	for a.packedCh != nil {
		select {
		case r := <-a.packedCh:
			delete(a.packing, r.id)
			a.packed[r.id] = r
		default:
			return
		}
	}
}
