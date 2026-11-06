package server

// The daemon is split into a coordinator and nodes (PLAN phase 4, step 1). The coordinator owns the queue,
// scheduling, locks, pools and job records. A node runs jobs: it writes a job's spec, launches its supervisor,
// watches the supervisor's status file and lock, writes cancel markers, and cleans up after a supervisor that
// died. The two talk through one call, Sync: the node reports on the jobs it holds and gets back what to start,
// what to cancel and which jobs it holds. Every Sync renews the node's lease; a node that stops syncing for
// LeaseSec loses its running jobs (orphaned), exactly as a vanished supervisor does today.
//
// Today every node is on the coordinator's machine and shares its home: the daemon runs a local node in-process
// (calling Sync directly), and `daleq node` runs one as its own process over the socket protocol. A node on
// another machine (step 2) uses the same call over the network, with its own home.

import (
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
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
}

// SyncRequest is one node sync.
type SyncRequest struct {
	Node    NodeInfo     `json:"node"`
	Reports []NodeReport `json:"reports,omitempty"`
}

// StartOrder tells a node to run a job.
type StartOrder struct {
	ID   string          `json:"id"`
	Spec supervisor.Spec `json:"spec"`
}

// Held is a job a node holds a lease on.
type Held struct {
	ID        string    `json:"id"`
	StartedAt time.Time `json:"started_at"`
}

// SyncResponse is the coordinator's answer.
type SyncResponse struct {
	Start          []StartOrder `json:"start,omitempty"`
	Cancel         []string     `json:"cancel,omitempty"`
	Held           []Held       `json:"held,omitempty"`
	LeaseSec       int          `json:"lease_sec"`
	OrphanGraceSec int          `json:"orphan_grace_sec"`
}

// NodeView is a node as `daleq nodes` shows it.
type NodeView struct {
	NodeInfo
	LastSync time.Time `json:"last_sync"`
	Running  int       `json:"running"`
	Lost     bool      `json:"lost,omitempty"` // its lease lapsed
}

type nodeState struct {
	info     NodeInfo
	lastSync time.Time
	lost     bool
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
		CPUBudget: d.Config.CPUBudget, IOSlots: d.Config.IOSlots, Version: Version}
}

// pickNodeLocked chooses where a job runs. With one node per cluster today this is the local node, or the only
// live node when the local one is off.
func (d *Daemon) pickNodeLocked() string {
	if !d.Config.NoLocalNode {
		return d.NodeID
	}
	ids := make([]string, 0, len(d.nodes))
	for id, n := range d.nodes {
		if !n.lost {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// Sync is the coordinator's side of a node sync.
func (d *Daemon) Sync(req SyncRequest) SyncResponse {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.Now()
	id := req.Node.ID
	n := d.nodes[id]
	if n == nil {
		n = &nodeState{}
		d.nodes[id] = n
		d.Logf("node %s joined (%s/%s)", id, req.Node.OS, req.Node.Arch)
	} else if n.lost {
		d.Logf("node %s is back", id)
	}
	// Leases run on the wall clock: they measure whether a node is still there, not scheduling time.
	n.info, n.lastSync, n.lost = req.Node, time.Now(), false

	for _, r := range req.Reports {
		j := d.jobs[r.ID]
		if j == nil || j.Node != id || (j.State != model.Running && j.State != model.Ready) {
			continue // a late report for a lease this node no longer holds: information only
		}
		d.applyReportLocked(j, r, now)
	}
	d.scheduleLocked()

	res := SyncResponse{LeaseSec: d.Config.LeaseSec, OrphanGraceSec: d.Config.OrphanGraceSec}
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
		res.Held = append(res.Held, Held{ID: j.ID, StartedAt: *j.StartedAt})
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
				j.ReadyAt = st.ReadyAt
			}
			d.finishLocked(j, now, state, st.ExitCode, reason)
			delete(d.live, j.ID)
			return
		}
		if st.State == model.Ready && j.State != model.Ready {
			j.State, j.ReadyAt = model.Ready, st.ReadyAt
			j.AddEvent(now, "ready (ready_on matched)")
			d.saveLocked(j)
			d.notifyLocked()
		}
	}
	if r.Orphaned {
		d.finishLocked(j, now, model.Orphaned, nil, "supervisor gone without an outcome")
		delete(d.live, j.ID)
	}
}

// expireLeasesLocked orphans the running jobs of nodes that stopped syncing. The in-process node never expires:
// it lives and dies with the daemon.
func (d *Daemon) expireLeasesLocked(now time.Time) {
	lease := time.Duration(d.Config.LeaseSec) * time.Second
	for id, n := range d.nodes {
		if n.lost || time.Since(n.lastSync) < lease || (id == d.NodeID && !d.Config.NoLocalNode) {
			continue
		}
		n.lost = true
		d.Logf("node %s stopped syncing; its lease lapsed", id)
		for _, j := range d.jobs {
			if j.Node == id && (j.State == model.Running || j.State == model.Ready) {
				d.finishLocked(j, now, model.Orphaned, nil, "node "+id+" stopped reporting (lease expired)")
				delete(d.live, j.ID)
			}
		}
	}
}

// Nodes lists the nodes that have synced.
func (d *Daemon) Nodes() []NodeView {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []NodeView
	for id, n := range d.nodes {
		v := NodeView{NodeInfo: n.info, LastSync: n.lastSync, Lost: n.lost}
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

// Coordinator is what a node syncs with: the daemon itself in-process, or a client over the socket.
type Coordinator interface {
	Sync(SyncRequest) (SyncResponse, error)
}

// direct is the in-process coordinator.
type direct struct{ d *Daemon }

func (c direct) Sync(r SyncRequest) (SyncResponse, error) { return c.d.Sync(r), nil }

// NodeAgent runs jobs for a coordinator on this machine.
type NodeAgent struct {
	Paths  store.Paths
	Info   NodeInfo
	Launch Launcher
	// Signal optionally nudges a supervisor to cancel (it also polls its cancel file).
	Signal func(pid int)
	Coord  Coordinator
	Every  time.Duration
	// Wake, if set, returns a channel closed when the coordinator has news (in-process only).
	Wake func() <-chan struct{}
	Logf func(format string, args ...any)

	held     []Held
	pending  []NodeReport // launch results not yet reported
	pids     map[string]int
	grace    time.Duration
	reported map[string]bool // terminal or orphaned outcome sent
}

// Run syncs until stop is closed.
func (a *NodeAgent) Run(stop <-chan struct{}) {
	if a.pids == nil {
		a.pids, a.reported = map[string]int{}, map[string]bool{}
	}
	if a.Logf == nil {
		a.Logf = func(string, ...any) {}
	}
	for {
		started := a.SyncOnce()
		if started { // tell the coordinator about the launches right away
			continue
		}
		var wake <-chan struct{}
		if a.Wake != nil {
			wake = a.Wake()
		}
		select {
		case <-stop:
			return
		case <-time.After(a.Every):
		case <-wake:
		}
	}
}

// SyncOnce reports, syncs and acts on the answer; it says whether it started any job.
func (a *NodeAgent) SyncOnce() bool {
	if a.pids == nil {
		a.pids, a.reported = map[string]int{}, map[string]bool{}
	}
	reports := append(a.pending, a.observe()...)
	a.pending = nil
	res, err := a.Coord.Sync(SyncRequest{Node: a.Info, Reports: reports})
	if err != nil {
		a.Logf("node %s: sync failed: %v", a.Info.ID, err)
		for _, r := range reports {
			if r.Launch != nil {
				a.pending = append(a.pending, r) // keep the launch news for the next try
			}
			delete(a.reported, r.ID)
		}
		return false
	}
	a.held = res.Held
	a.grace = time.Duration(res.OrphanGraceSec) * time.Second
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
	for _, id := range res.Cancel {
		_ = os.WriteFile(a.Paths.Cancel(id), nil, 0o644)
		if a.Signal != nil && a.pids[id] > 0 {
			a.Signal(a.pids[id])
		}
	}
	for _, o := range res.Start {
		a.pending = append(a.pending, NodeReport{ID: o.ID, Launch: a.start(o)})
	}
	return len(res.Start) > 0
}

func (a *NodeAgent) start(o StartOrder) *Launch {
	if err := os.MkdirAll(a.Paths.JobDir(o.ID), 0o755); err != nil {
		return &Launch{Err: err.Error()}
	}
	os.Remove(a.Paths.Status(o.ID))
	os.Remove(a.Paths.Cancel(o.ID))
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

// observe reads the supervisors of the held jobs.
func (a *NodeAgent) observe() []NodeReport {
	var out []NodeReport
	now := time.Now()
	for _, h := range a.held {
		if a.reported[h.ID] {
			continue
		}
		st, ok, _ := a.Paths.ReadStatus(h.ID)
		if ok {
			out = append(out, NodeReport{ID: h.ID, Status: &st})
			if st.State.Terminal() {
				a.reported[h.ID] = true
				continue
			}
		}
		if proc.LockHeld(a.Paths.SupervisorLock(h.ID)) || now.Sub(h.StartedAt) <= a.grace {
			continue
		}
		// The supervisor is gone. One last look: it may have written its outcome just before exiting.
		if st, ok, _ := a.Paths.ReadStatus(h.ID); ok && st.State.Terminal() {
			out = append(out, NodeReport{ID: h.ID, Status: &st})
		} else {
			if ok && st.ChildPID > 0 && st.ChildStartedAt != nil && proc.GroupAlive(st.ChildPID) {
				// Nobody watches it any more; kill it only if that pid is still the process we started.
				if started, known := proc.StartTime(st.ChildPID); known && absDur(started.Sub(*st.ChildStartedAt)) < 5*time.Second {
					proc.Kill(st.ChildPID)
				}
			}
			out = append(out, NodeReport{ID: h.ID, Orphaned: true})
		}
		a.reported[h.ID] = true
	}
	return out
}
