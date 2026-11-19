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

// The full state snapshot of a coordinator move, with the log time index (#46) and the handed mark (#42) in play:
// a job that ran on one node and was returned by a wait call moves to a coordinator on another node's home. Its
// time index moves with its log, so --since still reads it there. The handed mark is the daemon's memory and not
// part of the job's record: it is not in the state, the record on the new home has no such field, and a wait on
// the new coordinator marks the job again.
func TestMoveCarriesTheLogIndexAndDropsTheHandedMark(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	d.ClusterPort = "7787"
	near := ownHomeNode(t, d, "near")
	near.Info.Hostname = "near-host"
	far := ownHomeNode(t, d, "far")
	far.Info.Hostname = "far-host"
	near.SyncOnce() // the coordinator learns the names, so the job below is placed on near
	far.SyncOnce()

	r := req(t, "echo first; sleep 1.1; echo second")
	r.OriginHost, r.OriginOS = "near-host", "test"
	job, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		near.SyncOnce()
		if v, _ := d.Status(job.ID); v.State.Terminal() {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	v := waitDone(t, d, job.ID) // a wait call returns the result: it is handed over
	if v.State != model.Succeeded || v.Node != "near" || v.Handed != model.Succeeded {
		t.Fatalf("%s on %q, handed %q: %s", v.State, v.Node, v.Handed, v.KillReason)
	}
	if s, _ := d.Status(job.ID); s.Handed != model.Succeeded {
		t.Fatalf("status after the wait: handed %q", s.Handed)
	}
	// The coordinator's mirror of the node's output has the node's times. Which of the two lines the window
	// holds depends on where in its second the job started (the index counts in seconds), so the test only asks
	// that the window is read, holds the last line, and reads the same after the move.
	window := LogOptions{Since: "+1s"}
	before, err := d.LogsIn(job.ID, 0, 0, 0, window)
	if err != nil || !strings.Contains(before.Text, "second") || before.Window == nil {
		t.Fatalf("a window on the coordinator's mirror: %v %q", err, before.Text)
	}
	index, err := os.ReadFile(d.Paths.LogIndex(job.ID))
	if err != nil || len(index) == 0 {
		t.Fatalf("the coordinator's mirror has no time index: %v", err)
	}
	if _, err := os.Stat(far.Paths.JobDir(job.ID)); err == nil {
		t.Fatal("the job is on the target's home before the move: the test would prove nothing")
	}

	far.Promoted = make(chan struct{})
	far.OnPromote = func(p Promote) error {
		f, err := blob.In(d.Paths.Root).Open(p.Blob)
		if err != nil {
			return err
		}
		defer f.Close()
		d.blobFetched(p.Blob)
		return TakeOver(far.Paths, f)
	}
	if err := d.StartMove(MoveRequest{Node: "far"}, "7787"); err != nil {
		t.Fatal(err)
	}
	far.SyncOnce()

	for _, name := range []string{far.Paths.Log(job.ID), far.Paths.LogIndex(job.ID), far.Paths.JobFile(job.ID)} {
		if _, err := os.Stat(name); err != nil {
			t.Fatalf("the state did not carry %s: %v", name, err)
		}
	}
	if moved, err := os.ReadFile(far.Paths.LogIndex(job.ID)); err != nil || string(moved) != string(index) {
		t.Fatalf("the time index changed on the way: %v\nwas %q\nis  %q", err, index, moved)
	}
	record, err := os.ReadFile(far.Paths.JobFile(job.ID))
	if err != nil || strings.Contains(string(record), `"handed"`) {
		t.Fatalf("the job's record carries the handed mark: %v\n%s", err, record)
	}

	d2, err := New(far.Paths, Config{PollMillis: 30}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	d2.NodeID = "far"
	d2.SignalSupervisor = func(int) {}
	d2.Start()
	defer d2.Stop()
	moved, err := d2.Status(job.ID)
	if err != nil || moved.State != model.Succeeded {
		t.Fatalf("history did not move: %v %v", moved.State, err)
	}
	if moved.Handed != "" {
		t.Fatalf("the new coordinator starts with a handed mark it never gave: %q", moved.Handed)
	}
	after, err := d2.LogsIn(job.ID, 0, 0, 0, window)
	if err != nil {
		t.Fatalf("a window on the moved job: %v", err)
	}
	if after.Text != before.Text || after.Window == nil || *after.Window != *before.Window {
		t.Fatalf("the window reads differently after the move:\nbefore %q %+v\nafter  %q %+v", before.Text, before.Window, after.Text, after.Window)
	}
	g, err := d2.GrepLogsIn(job.ID, "second", 0, 0, LogOptions{Since: "+1s", Before: 1})
	if err != nil || g.Matches != 1 || g.Window == nil || !strings.Contains(g.Text, "second") {
		t.Fatalf("grep with context in a window on the moved job: %v %+v", err, g)
	}
	// A wait on the new coordinator hands the result over again, and a list shows it.
	if w := waitDone(t, d2, job.ID); w.Handed != model.Succeeded {
		t.Fatalf("handed after a wait on the new coordinator: %q", w.Handed)
	}
	for _, l := range d2.List(10, true) {
		if l.ID == job.ID && l.Handed != model.Succeeded {
			t.Fatalf("list: handed %q", l.Handed)
		}
	}
}
