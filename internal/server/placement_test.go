//go:build !windows

package server

import (
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// twoNodes is a coordinator without a node of its own and two own-home nodes with the given infos, syncing.
func twoNodes(t *testing.T, a, b NodeInfo) (*Daemon, *NodeAgent, *NodeAgent) {
	t.Helper()
	d, _ := coordinatorOnly(t, Config{})
	na, nb := ownHomeNode(t, d, a.ID), ownHomeNode(t, d, b.ID)
	na.Info, nb.Info = a, b
	na.Info.Home, nb.Info.Home = "", ""
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go na.Run(stop)
	go nb.Run(stop)
	waitFor(t, "both nodes", func() bool {
		ns := d.Nodes()
		return len(ns) == 2 && ns[0].CPUBudget > 0 && ns[1].CPUBudget > 0
	})
	return d, na, nb
}

func linuxNode(id string, budget int, caps map[string]string) NodeInfo {
	return NodeInfo{ID: id, OS: "linux", Arch: "amd64", CPUBudget: budget, IOSlots: 4, Caps: caps, CapsKnown: true}
}

func TestLeastLoadedNodeAndWaitingReason(t *testing.T) {
	d, _, _ := twoNodes(t, linuxNode("a", 2, nil), linuxNode("b", 2, nil))
	var ids []string
	for i := 0; i < 3; i++ {
		r := req(t, "sleep 2")
		r.Weight = 2
		v, err := d.Submit(r)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	waitFor(t, "two running", func() bool {
		a, _ := d.Status(ids[0])
		b, _ := d.Status(ids[1])
		return a.State == model.Running && b.State == model.Running
	})
	a, _ := d.Status(ids[0])
	b, _ := d.Status(ids[1])
	if a.Node == b.Node {
		t.Fatalf("both on %s: the least loaded node should take the second", a.Node)
	}
	c, _ := d.Status(ids[2])
	if c.State != model.Queued || !strings.Contains(c.Waiting, "cpu 2/2") {
		t.Fatalf("third: %s, waiting %q", c.State, c.Waiting)
	}
	if v := waitDone(t, d, ids[2]); v.State != model.Succeeded {
		t.Fatal(v.State)
	}
}

func TestNeedsImpossibleInstallOrWait(t *testing.T) {
	d, _, _ := twoNodes(t, linuxNode("a", 4, map[string]string{"go": "1.23.2"}), linuxNode("b", 4, map[string]string{}))
	submit := func(mod func(*model.Request)) (model.View, error) {
		r := req(t, "echo hi")
		mod(&r)
		return d.Submit(r)
	}
	if _, err := submit(func(r *model.Request) { r.Needs = []string{"xcode"} }); err == nil ||
		!strings.Contains(err.Error(), "impossible in this cluster") || !strings.Contains(err.Error(), "xcode cannot exist on linux") {
		t.Fatalf("xcode on linux nodes: %v", err)
	}
	if _, err := submit(func(r *model.Request) { r.Needs = []string{"go>=1.99"} }); err == nil ||
		!strings.Contains(err.Error(), "install go>=1.99 on a (it has go 1.23.2)") {
		t.Fatalf("newer go: %v", err)
	}
	if _, err := submit(func(r *model.Request) { r.OS = "windows" }); err == nil || !strings.Contains(err.Error(), "impossible") {
		t.Fatalf("windows job: %v", err)
	}
	v, err := submit(func(r *model.Request) { r.Needs = []string{"go>=1.23"} })
	if err != nil {
		t.Fatal(err)
	}
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded || v.Node != "a" {
		t.Fatalf("go job: %s on %q", v.State, v.Node)
	}
	v, _ = submit(func(r *model.Request) { r.Node = "b" })
	if v = waitDone(t, d, v.ID); v.Node != "b" {
		t.Fatalf("pinned job ran on %q", v.Node)
	}
}

func TestJobWaitsWhileNodeDetects(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	na, nb := ownHomeNode(t, d, "a"), ownHomeNode(t, d, "b")
	na.Info = linuxNode("a", 4, nil)
	na.Info.CapsKnown = false
	nb.Info = linuxNode("b", 4, nil)
	na.SyncOnce()
	nb.SyncOnce()
	r := req(t, "echo hi")
	r.Needs = []string{"git"}
	v, err := d.Submit(r) // b knows it has no git (install), a has not reported yet: wait for a
	if err != nil {
		t.Fatal(err)
	}
	na.SyncOnce()
	if s, _ := d.Status(v.ID); s.State != model.Queued || !strings.Contains(s.Waiting, "has not reported its tools") {
		t.Fatalf("%s %q", s.State, s.Waiting)
	}
	na.Info.Caps, na.Info.CapsKnown = map[string]string{"git": "2.45"}, true // detection finished
	stop := make(chan struct{})
	defer close(stop)
	go na.Run(stop)
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded || v.Node != "a" {
		t.Fatalf("%s on %q: %s", v.State, v.Node, v.KillReason)
	}
}

func TestLockScopes(t *testing.T) {
	d, _, _ := twoNodes(t, linuxNode("a", 4, nil), linuxNode("b", 4, nil))
	run := func(scope string) (model.View, model.View) {
		var vs []model.View
		for _, node := range []string{"a", "b"} {
			r := req(t, "sleep 1")
			r.Node, r.Locks = node, []model.Lock{{Name: "deploy", Scope: scope}}
			v, err := d.Submit(r)
			if err != nil {
				t.Fatal(err)
			}
			vs = append(vs, v)
		}
		time.Sleep(300 * time.Millisecond)
		x, _ := d.Status(vs[0].ID)
		y, _ := d.Status(vs[1].ID)
		waitDone(t, d, vs[0].ID)
		waitDone(t, d, vs[1].ID)
		return x, y
	}
	if x, y := run(model.ScopeNode); x.State != model.Running || y.State != model.Running {
		t.Fatalf("node-scope locks on two nodes: %s, %s", x.State, y.State)
	}
	if x, y := run(model.ScopeCluster); x.State == model.Running && y.State == model.Running {
		t.Fatal("a cluster-scope lock was held on two nodes at once")
	}
}

// A request prepared on another machine is not checked against the coordinator's disk.
func TestPreparedElsewhereSkipsLocalChecks(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	_, err := d.Submit(model.Request{Cmd: "true", Cwd: "/no/such/dir/on/the/coordinator", Key: "-", Prepared: true,
		Origin: "far-away", OriginHost: "far-away"})
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if _, err := d.Submit(model.Request{Cmd: "true", Cwd: "/no/such/dir/on/the/coordinator", Key: "-"}); err == nil {
		t.Fatal("an unprepared request with a missing cwd was accepted")
	}
}
