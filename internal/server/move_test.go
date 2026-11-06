//go:build !windows

package server

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
)

// The coordinator hands its role to a node while a job runs there: the node takes the state, the old coordinator
// redirects, and a coordinator started on the node's home finishes the job with its real output.
func TestMoveCoordinatorKeepsRunningJobs(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	d.ClusterPort = "7787"
	far := ownHomeNode(t, d, "far")
	far.Info.Hostname = "far-host"
	done := map[string]model.View{}
	onFar := func(cmd string) model.Request {
		r := req(t, cmd)
		r.OriginHost, r.OriginOS = "far-host", "test"
		return r
	}
	finished, err := d.Submit(onFar("echo finished-before"))
	if err != nil {
		t.Fatal(err)
	}
	far.SyncOnce()
	far.SyncOnce()
	for i := 0; i < 50 && done["x"].ID == ""; i++ { // let the short job end before the move
		far.SyncOnce()
		if v, _ := d.Status(finished.ID); v.State == model.Succeeded {
			done["x"] = v
		}
		time.Sleep(30 * time.Millisecond)
	}
	running, err := d.Submit(onFar("echo started; sleep 1.5; echo still-here-after-the-move"))
	if err != nil {
		t.Fatal(err)
	}
	far.SyncOnce() // start order
	far.SyncOnce() // launch report
	if v, _ := d.Status(running.ID); v.State != model.Running || v.Node != "far" {
		t.Fatalf("%s on %q", v.State, v.Node)
	}

	promoted := false
	far.Promoted = make(chan struct{})
	far.OnPromote = func(p Promote) error {
		f, err := blob.In(d.Paths.Root).Open(p.Blob)
		if err != nil {
			return err
		}
		defer f.Close()
		d.blobFetched(p.Blob) // what the HTTPS GET of the state does
		promoted = true
		return TakeOver(far.Paths, f)
	}
	if err := d.StartMove(MoveRequest{Node: "far"}, "7787"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Submit(req(t, "echo during")); err == nil || !strings.Contains(err.Error(), "moving") {
		t.Fatalf("submit during the move: %v", err)
	}
	far.SyncOnce()
	if !promoted {
		t.Fatal("the target was not promoted")
	}
	if res := d.Sync(SyncRequest{Node: NodeInfo{ID: "other"}}); res.Redirect != "far-host:7787" {
		t.Fatalf("redirect %q", res.Redirect)
	}

	// The new coordinator, on the node's home: its own in-process node picks the running job up.
	d2, err := New(far.Paths, Config{PollMillis: 30}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	d2.NodeID = "far"
	d2.SignalSupervisor = func(int) {}
	d2.Start()
	defer d2.Stop()
	v := waitDone(t, d2, running.ID)
	if v.State != model.Succeeded || !strings.Contains(v.Tail, "still-here-after-the-move") || !strings.Contains(v.Tail, "started") {
		t.Fatalf("%s %q\n%s", v.State, v.KillReason, v.Tail)
	}
	if v, err := d2.Status(finished.ID); err != nil || v.State != model.Succeeded {
		t.Fatalf("history did not move: %v %v", v.State, err)
	}
	if _, err := os.Stat(far.Paths.JobFile(running.ID)); err != nil {
		t.Fatal("no job record on the new coordinator's home")
	}
}

// A coordinator rebuilt from an older state adopts jobs its nodes say they run.
func TestAdoptsRunningJobsItDoesNotKnow(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	res := d.Sync(SyncRequest{Node: NodeInfo{ID: "n9"}, Running: []RunningJob{{ID: "20260101-000000-abcd", StartedAt: time.Now(), Cmd: "make", Cwd: "/w"}}})
	if len(res.Held) != 1 || res.Held[0].ID != "20260101-000000-abcd" {
		t.Fatalf("%+v", res.Held)
	}
	v, err := d.Status("20260101-000000-abcd")
	if err != nil || v.State != model.Running || v.Node != "n9" {
		t.Fatalf("%v %s %q", err, v.State, v.Node)
	}
}
