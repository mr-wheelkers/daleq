package server

import (
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// --if-node-up: a job pinned to a node that is not reporting fails at once, with the reason, instead of waiting
// for the node (and holding a --wait for its nine minutes).
func TestIfNodeUpFailsAJobWhoseNodeIsNotReporting(t *testing.T) {
	d, a := coordinatorOnly(t, Config{LeaseSec: 1})
	a.SyncOnce()
	waitFor(t, "lease lapsed", func() bool { ns := d.Nodes(); return len(ns) == 1 && ns[0].Lost })
	r := req(t, "echo hi")
	r.Node, r.IfNodeUp = "n1", true
	v, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	v = waitDone(t, d, v.ID)
	if v.State != model.Failed || !strings.Contains(v.KillReason, "cannot run: n1 is not reporting") ||
		!strings.Contains(v.KillReason, "--if-node-up") {
		t.Fatalf("%s %q", v.State, v.KillReason)
	}
	// While the node reports, the flag changes nothing.
	a.SyncOnce()
	r = req(t, "echo hi")
	r.Node, r.IfNodeUp = "n1", true
	v, err = d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := d.Status(v.ID); s.State == model.Failed {
		t.Fatalf("failed although its node reports: %q", s.KillReason)
	}
	d.Cancel(v.ID)
}

// A job that waits for CPU says which jobs hold it, and a job that waits behind a starving one says which.
func TestWaitingForCPUNamesTheJobsThatHoldIt(t *testing.T) {
	d := newDaemon(t, Config{CPUBudget: 2})
	a, _ := d.Submit(req(t, "sleep 5"))
	b, _ := d.Submit(req(t, "sleep 5"))
	waitFor(t, "both running", func() bool {
		sa, _ := d.Status(a.ID)
		sb, _ := d.Status(b.ID)
		return sa.State == model.Running && sb.State == model.Running
	})
	c, _ := d.Submit(req(t, "echo waiting"))
	waitFor(t, "the third waits", func() bool { s, _ := d.Status(c.ID); return s.Waiting != "" })
	s, _ := d.Status(c.ID)
	for _, want := range []string{"cpu 2/2 on ", ": taken by ", a.ID[len(a.ID)-4:] + " (1", b.ID[len(b.ID)-4:] + " (1"} {
		if !strings.Contains(s.Waiting, want) {
			t.Errorf("%q lacks %q", s.Waiting, want)
		}
	}
	for _, id := range []string{a.ID, b.ID, c.ID} {
		d.Cancel(id)
	}
}
