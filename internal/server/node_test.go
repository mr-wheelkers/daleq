//go:build !windows

package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// coordinatorOnly is a daemon that runs nothing itself, plus a node the test drives by hand.
func coordinatorOnly(t *testing.T, cfg Config) (*Daemon, *NodeAgent) {
	t.Helper()
	cfg.NoLocalNode = true
	d := newDaemon(t, cfg)
	a := &NodeAgent{Paths: d.Paths, Info: NodeInfo{ID: "n1", OS: "test", Arch: "x"}, Launch: inProcess, Coord: direct{d}}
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
	d, a := coordinatorOnly(t, Config{LeaseSec: 1})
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

func TestLostStartOrderEndsAsOrphan(t *testing.T) {
	d, a := coordinatorOnly(t, Config{OrphanGraceSec: 1})
	v, _ := d.Submit(req(t, "echo never"))
	d.Sync(SyncRequest{Node: a.Info}) // the answer with the start order is lost on the way
	stop := make(chan struct{})
	defer close(stop)
	a.Every = 30 * time.Millisecond
	go a.Run(stop)
	if v = waitDone(t, d, v.ID); v.State != model.Orphaned {
		t.Fatalf("%s %q", v.State, v.KillReason)
	}
}
