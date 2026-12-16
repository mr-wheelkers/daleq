package server

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// coordinatorOnly is a daemon that runs nothing itself, plus a node the test drives by hand.
func coordinatorOnly(t *testing.T, cfg Config) (*Daemon, *NodeAgent) {
	t.Helper()
	cfg.NoLocalNode = true
	d := newDaemon(t, cfg)
	a := &NodeAgent{Paths: d.Paths, Info: NodeInfo{ID: "n1", OS: "test", Arch: "x"}, Launch: inProcess, Coord: direct{d},
		ReportPools: true}
	return d, a
}

func TestJobWaitsForANodeThenRunsOnIt(t *testing.T) {
	d, a := coordinatorOnly(t, Config{})
	v, _ := d.Submit(req(t, "echo hi"))
	time.Sleep(100 * time.Millisecond)
	if s, _ := d.Status(v.ID); s.State != model.Queued {
		t.Fatalf("ran without a node: %s", s.State)
	}
	stop := make(chan struct{})
	defer close(stop)
	a.Every = 30 * time.Millisecond
	go a.Run(stop)
	v = waitDone(t, d, v.ID)
	if v.State != model.Succeeded || v.Node != "n1" || v.SupervisorPID == 0 {
		t.Fatalf("%s node %q pid %d", v.State, v.Node, v.SupervisorPID)
	}
	var started bool
	for _, e := range v.Events {
		started = started || strings.HasPrefix(e.What, "started on n1")
	}
	if !started {
		t.Fatalf("%+v", v.Events)
	}
	if ns := d.Nodes(); len(ns) != 1 || ns[0].ID != "n1" || ns[0].Lost {
		t.Fatalf("%+v", ns)
	}
}

// A plugin's progress counts travel from the supervisor's status.json through the node's sync to the view.
func TestProgressTravelsWithTheNodeSync(t *testing.T) {
	d, a := coordinatorOnly(t, Config{})
	a.SyncOnce()
	stop := make(chan struct{})
	defer close(stop)
	a.Every = 30 * time.Millisecond
	go a.Run(stop)
	v, err := d.Submit(model.Request{Plugin: "fake", Args: json.RawMessage(`{"mode":"count","sleep":"1.5"}`), Cwd: t.TempDir(), Key: "-"})
	if err != nil {
		t.Fatal(err)
	}
	want := model.Progress{Label: "steps", Done: 2, Total: 3}
	waitFor(t, "progress", func() bool {
		s, _ := d.Status(v.ID)
		return s.Progress != nil && *s.Progress == want && s.Phase == "counting" && s.Node == "n1"
	})
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded || v.Progress != nil {
		t.Fatalf("%s, progress after the end: %+v", v.State, v.Progress)
	}
	if got := want.String(); got != "steps 2/3" {
		t.Fatal(got)
	}
	if got := (model.Progress{Label: "tests", Done: 7}).String(); got != "tests 7" {
		t.Fatal(got)
	}
}

func TestCancelReachesTheNode(t *testing.T) {
	d, a := coordinatorOnly(t, Config{})
	stop := make(chan struct{})
	defer close(stop)
	a.Every = 30 * time.Millisecond
	go a.Run(stop)
	v, _ := d.Submit(req(t, "sleep 30"))
	waitFor(t, "running", func() bool { s, _ := d.Status(v.ID); return s.State == model.Running && s.SupervisorPID != 0 })
	d.Cancel(v.ID)
	if v = waitDone(t, d, v.ID); v.State != model.Cancelled {
		t.Fatal(v.State)
	}
}

func TestSilentNodeLosesItsLease(t *testing.T) {
	d, a := coordinatorOnly(t, Config{LeaseSec: 1, LostGraceSec: -1})
	v, _ := d.Submit(req(t, "sleep 3"))
	a.SyncOnce() // gets the start order and launches
	a.SyncOnce() // reports the launch
	if s, _ := d.Status(v.ID); s.State != model.Running || s.SupervisorPID == 0 {
		t.Fatalf("%s %d", s.State, s.SupervisorPID)
	}
	// The node goes quiet (machine asleep, network gone).
	v = waitDone(t, d, v.ID)
	if v.State != model.Orphaned || !strings.Contains(v.KillReason, "lease expired") {
		t.Fatalf("%s %q", v.State, v.KillReason)
	}
	if ns := d.Nodes(); len(ns) != 1 || !ns[0].Lost {
		t.Fatalf("%+v", ns)
	}
	// It comes back: late news about a lease it no longer holds changes nothing.
	a.SyncOnce()
	if ns := d.Nodes(); ns[0].Lost {
		t.Fatal("node still marked lost after syncing")
	}
	if s, _ := d.Status(v.ID); s.State != model.Orphaned {
		t.Fatal(s.State)
	}
}

// A lost start order on a node sharing the coordinator's home: the job is queued again and runs (see
// TestLostStartOrderIsQueuedAgain for a node with a home of its own).
func TestLostStartOrderRunsAgain(t *testing.T) {
	d, a := coordinatorOnly(t, Config{OrphanGraceSec: 1})
	v, _ := d.Submit(req(t, "echo ran"))
	d.Sync(SyncRequest{Node: a.Info}) // the answer with the start order is lost on the way
	stop := make(chan struct{})
	defer close(stop)
	a.Every = 30 * time.Millisecond
	go a.Run(stop)
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded {
		t.Fatalf("%s %q", v.State, v.KillReason)
	}
}

// ownHomeNode is a node with a home of its own, as on another machine: nothing it writes is visible to the
// coordinator except through Sync.
func ownHomeNode(t *testing.T, d *Daemon, id string) *NodeAgent {
	t.Helper()
	paths := store.Paths{Root: t.TempDir()}
	if err := paths.Ensure(); err != nil {
		t.Fatal(err)
	}
	a := &NodeAgent{Paths: paths, Info: NodeInfo{ID: id, OS: "test", Arch: "x"}, Launch: inProcess, Coord: direct{d},
		Every: 30 * time.Millisecond, ReportPools: true}
	a.SyncOnce() // join, with its pools
	return a
}

func TestOwnHomeNodeShipsOutputAndOutcome(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	a := ownHomeNode(t, d, "far")
	stop := make(chan struct{})
	defer close(stop)
	go a.Run(stop)
	// More output than one sync carries, so the outcome has to wait for the mirror to catch up.
	v, _ := d.Submit(req(t, `i=0; while [ $i -lt 3000 ]; do printf '%0700d\n' $i; i=$((i+1)); done; echo last line`))
	v = waitDone(t, d, v.ID)
	if v.State != model.Succeeded || v.Node != "far" {
		t.Fatalf("%s on %q: %s", v.State, v.Node, v.KillReason)
	}
	if want := a.Paths.LogSize(v.ID); v.LogSize != want || want < 2*chunkMax {
		t.Fatalf("mirror has %d bytes, node %d", v.LogSize, want)
	}
	if !strings.HasSuffix(strings.TrimSpace(v.Tail), "last line") {
		t.Fatalf("tail: %q", v.Tail)
	}
	if d.Paths.HomeID() == a.Paths.HomeID() {
		t.Fatal("homes share an id")
	}
	if _, err := os.Stat(d.Paths.Spec(v.ID)); err == nil {
		t.Fatal("the node wrote into the coordinator's home")
	}
}

func TestOwnHomeNodeShipsPluginResultAndKeepsLogCapGaps(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{MaxLogMB: 1})
	a := ownHomeNode(t, d, "far")
	stop := make(chan struct{})
	defer close(stop)
	go a.Run(stop)
	// 3 MB through a 1 MB cap: the node drops the middle, and the mirror must skip the same range.
	v, _ := d.Submit(req(t, `i=0; while [ $i -lt 4000 ]; do printf '%0799d\n' $i; i=$((i+1)); done; echo done`))
	v = waitDone(t, d, v.ID)
	if v.State != model.Succeeded {
		t.Fatalf("%s %s", v.State, v.KillReason)
	}
	if v.LogSize != a.Paths.LogSize(v.ID) || v.LogDropped == 0 {
		t.Fatalf("size %d (node %d), dropped %d (node %d)", v.LogSize, a.Paths.LogSize(v.ID), v.LogDropped, a.Paths.LogDropped(v.ID))
	}
	text, _, _ := d.Paths.ReadLog(v.ID, v.LogSize-5, 0)
	if string(text) != "done\n" {
		t.Fatalf("end of mirror: %q", text)
	}

	p, err := d.Submit(model.Request{Plugin: "fake", Args: json.RawMessage(`{"mode":"count","sleep":"0.2"}`), Cwd: t.TempDir(), Key: "-"})
	if err != nil {
		t.Fatal(err)
	}
	if p = waitDone(t, d, p.ID); p.State != model.Succeeded || len(p.Result) == 0 {
		t.Fatalf("%s, result %q", p.State, p.Result)
	}
}

func TestHealsRunInTheNodesHome(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	a := ownHomeNode(t, d, "far")
	d.mu.Lock()
	if d.pools["dev"] != nil {
		d.mu.Unlock()
		t.Fatal("a coordinator without a node has pools of its own")
	}
	p := d.pools["dev@far"]
	if p == nil {
		d.mu.Unlock()
		t.Fatalf("the node's pool did not arrive: %v", d.poolsNamed("dev"))
	}
	p.Slots[0].State = plugin.SlotDirty
	d.enqueueHealLocked(model.SlotRef{Pool: "dev@far", Index: 1})
	j := ""
	for id, job := range d.jobs {
		if job.Request.HealSlot != nil {
			j = id
		}
	}
	d.mu.Unlock()
	a.SyncOnce()
	spec, err := os.ReadFile(a.Paths.Spec(j))
	if err != nil {
		t.Fatal(err)
	}
	root, _ := json.Marshal(a.Paths.Root) // as the spec writes it: a Windows path has its backslashes escaped
	if !strings.Contains(string(spec), strings.Trim(string(root), `"`)) {
		t.Fatalf("heal spec does not run in the node's home: %s", spec)
	}
}
