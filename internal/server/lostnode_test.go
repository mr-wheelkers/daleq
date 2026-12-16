package server

import (
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// runningOn submits a job and has node start it; it returns once the job's supervisor is up.
func runningOn(t *testing.T, d *Daemon, node *NodeAgent, cmd string) string {
	t.Helper()
	v, err := d.Submit(req(t, cmd))
	if err != nil {
		t.Fatal(err)
	}
	node.SyncOnce() // start order
	node.SyncOnce() // launch report
	if s, _ := d.Status(v.ID); s.State != model.Running {
		t.Fatalf("not running: %s", s.State)
	}
	for i := 0; i < 200 && !proc.LockHeld(node.Paths.SupervisorLock(v.ID)); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	return v.ID
}

// quiet makes node look silent for that long and runs the lease check.
func quiet(d *Daemon, node string, since time.Duration) {
	d.mu.Lock()
	d.nodes[node].lastSync = time.Now().Add(-since)
	d.expireLeasesLocked(d.Now())
	d.mu.Unlock()
}

// A node that cannot reach the coordinator for a while (the coordinator was busy, the network blinked) keeps
// running its job. The coordinator marks the node lost at once but keeps the job running in its records for the
// grace period, says so, and carries on when the node reports again.
func TestLostNodeKeepsItsJobsForTheGracePeriod(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{LeaseSec: 30})
	far := ownHomeNode(t, d, "far")
	id := runningOn(t, d, far, "sleep 2")

	quiet(d, "far", 2*time.Minute) // past the lease, inside the grace (300 s)
	if ns := d.Nodes(); len(ns) != 1 || !ns[0].Lost {
		t.Fatalf("the node is not marked lost: %+v", ns)
	}
	s, _ := d.Status(id)
	if s.State != model.Running || !strings.Contains(s.Phase, "far is not reporting (waiting for it until ") {
		t.Fatalf("%s, phase %q", s.State, s.Phase)
	}
	if e := s.Events[len(s.Events)-1].What; !strings.Contains(e, "may still run there") {
		t.Fatalf("no event says why: %q", e)
	}

	// Back: the job was never taken from it, and its outcome is the node's.
	deadline := time.Now().Add(20 * time.Second)
	for {
		far.SyncOnce()
		if s, _ = d.Status(id); s.State.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %s", s.State)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if s.State != model.Succeeded {
		t.Fatalf("%s %q", s.State, s.KillReason)
	}
}

// Past the grace period the job is orphaned. When the node then comes back and still runs it, the coordinator takes
// it back instead of stopping it, and the job ends with its own outcome.
func TestOrphanedJobIsTakenBackWhenItsNodeReturns(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{LeaseSec: 30})
	far := ownHomeNode(t, d, "far")
	id := runningOn(t, d, far, "sleep 3")

	quiet(d, "far", 10*time.Minute)
	s, _ := d.Status(id)
	if s.State != model.Orphaned || !strings.Contains(s.KillReason, "lease expired") {
		t.Fatalf("after the grace period: %s %q", s.State, s.KillReason)
	}

	far.SyncOnce() // the coordinator asks what it runs
	far.SyncOnce() // it lists the job: taken back
	if s, _ = d.Status(id); s.State != model.Running || s.FinishedAt != nil || s.KillReason != "" {
		t.Fatalf("not taken back: %s finished %v %q", s.State, s.FinishedAt, s.KillReason)
	}
	deadline := time.Now().Add(20 * time.Second)
	for !s.State.Terminal() {
		if time.Now().After(deadline) {
			t.Fatalf("still %s", s.State)
		}
		time.Sleep(50 * time.Millisecond)
		far.SyncOnce()
		s, _ = d.Status(id)
	}
	if s.State != model.Succeeded {
		t.Fatalf("%s %q", s.State, s.KillReason)
	}
}

// Not taken back: the same work was submitted again while the job counted as orphaned. Two runs of it must not
// both count, so the node is told to stop the old one.
func TestOrphanedJobThatWasSubmittedAgainIsNotTakenBack(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{LeaseSec: 30})
	far := ownHomeNode(t, d, "far")
	id := runningOn(t, d, far, "sleep 30")
	quiet(d, "far", 10*time.Minute)

	again, err := d.Submit(req(t, "sleep 30")) // same command, same key
	if err != nil {
		t.Fatal(err)
	}
	if again.ID == id {
		t.Fatal("the submit attached to the orphaned job")
	}
	d.Cancel(again.ID)
	far.SyncOnce()
	far.SyncOnce()
	if s, _ := d.Status(id); s.State != model.Orphaned {
		t.Fatalf("taken back although it was submitted again: %s", s.State)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		far.SyncOnce()
		if st, ok, _ := far.Paths.ReadStatus(id); ok && st.State.Terminal() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the old run still runs on the node")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The time the coordinator itself did not run (its machine slept, its own jobs took every CPU) does not count
// against the nodes: they could not have been heard.
func TestACoordinatorThatStalledDoesNotExpireItsNodes(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{LeaseSec: 30, LostGraceSec: -1})
	far := ownHomeNode(t, d, "far")
	id := runningOn(t, d, far, "sleep 30")
	defer d.Cancel(id)

	now := time.Now()
	d.mu.Lock()
	d.lastPoll = now.Add(-3 * time.Minute) // the last time this daemon looked
	d.nodes["far"].lastSync = now.Add(-3*time.Minute - time.Second)
	d.forgiveStallLocked(now)
	d.expireLeasesLocked(d.Now())
	lost := d.nodes["far"].lost
	d.mu.Unlock()
	if s, _ := d.Status(id); lost || s.State != model.Running {
		t.Fatalf("lost %v, job %s", lost, s.State)
	}

	// A node that stays quiet after the coordinator is back does lapse.
	d.mu.Lock()
	d.nodes["far"].lastSync = now.Add(-time.Minute)
	d.forgiveStallLocked(now.Add(time.Second))
	d.expireLeasesLocked(d.Now())
	lost = d.nodes["far"].lost
	d.mu.Unlock()
	if s, _ := d.Status(id); !lost || s.State != model.Orphaned {
		t.Fatalf("lost %v, job %s", lost, s.State)
	}
}
