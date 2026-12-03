package client_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/suptest"
)

// A wait in progress outlives the daemon going away for a moment (a restart for an update): it reconnects and
// returns the job's real outcome instead of failing with a read error.
func TestWaitSurvivesTheDaemonGoingAway(t *testing.T) {
	root, err := os.MkdirTemp("", "tw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	p := store.Paths{Root: root}
	d, err := server.New(p, server.Config{PollMillis: 30}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	d.SignalSupervisor = func(int) {}
	l, err := d.Serve(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	d.Start()
	defer d.Stop()
	cl := client.Client{Paths: p}
	res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &model.Request{Shell: suptest.Shell(), Cmd: "sleep 1.5; echo done", Cwd: root, Key: "-", Kind: model.IO}})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		v   model.View
		err error
	}
	l.Close() // the daemon is away (restarting): connections fail
	got := make(chan result, 1)
	go func() {
		v, err := cl.WaitFor(res.Job.ID, 20*time.Second, false, nil)
		got <- result{v, err}
	}()
	time.Sleep(700 * time.Millisecond)
	if l, err = d.Serve(p.Socket()); err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	r := <-got
	if r.err != nil || r.v.State != model.Succeeded || r.v.Tail != "done" {
		t.Fatalf("wait across the daemon going away: %v %s %q", r.err, r.v.State, r.v.Tail)
	}
}
