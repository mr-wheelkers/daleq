//go:build !windows

package server_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mr-wheelkers/claude-the-dispatcher/internal/client"
	"github.com/mr-wheelkers/claude-the-dispatcher/internal/model"
	"github.com/mr-wheelkers/claude-the-dispatcher/internal/server"
	"github.com/mr-wheelkers/claude-the-dispatcher/internal/store"
	"github.com/mr-wheelkers/claude-the-dispatcher/internal/supervisor"
)

func TestOverTheSocket(t *testing.T) {
	root, err := os.MkdirTemp("", "td") // short: unix socket paths are limited to ~104 bytes
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	p := store.Paths{Root: root}
	t.Setenv("TASKD_SOCKET", filepath.Join(root, "s.sock"))
	d, err := server.New(p, server.Config{PollMillis: 30}, func(p store.Paths, id string) (int, error) {
		go supervisor.Run(p, id, supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 200 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second})
		return os.Getpid(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d.SignalSupervisor = func(int) {}
	l, err := d.Serve(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	d.Start()
	defer d.Stop()
	if _, err := d.Serve(p.Socket()); err == nil {
		t.Fatal("a second daemon on the same socket must be refused")
	}

	cl := client.Client{Paths: p}
	res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &model.Request{Cmd: "echo over-the-wire", Cwd: root, Key: "-"}})
	if err != nil {
		t.Fatal(err)
	}
	v, err := cl.WaitFor(res.Job.ID, 10*time.Second, false, nil)
	if err != nil || v.State != model.Succeeded || v.Tail != "over-the-wire" || v.FinishedAt == nil {
		t.Fatalf("%v %s %q", err, v.State, v.Tail)
	}
	if _, err := cl.Call(server.Request{Op: server.OpStatus, Ref: "missing"}); err == nil {
		t.Fatal("unknown job should be an error")
	}
	if _, err := cl.Call(server.Request{Op: "bogus"}); err == nil {
		t.Fatal("unknown op should be an error")
	}
	// Bounded client-side wait on a long job.
	res, _ = cl.Call(server.Request{Op: server.OpSubmit, Job: &model.Request{Cmd: "sleep 10", Cwd: root, Key: "-"}})
	start := time.Now()
	v, err = cl.WaitFor(res.Job.ID, 500*time.Millisecond, false, nil)
	if err != nil || v.State.Terminal() || time.Since(start) > 3*time.Second {
		t.Fatalf("%v %s %s", err, v.State, time.Since(start))
	}
	cl.Call(server.Request{Op: server.OpCancel, Ref: res.Job.ID})
	if v, _ := cl.WaitFor(res.Job.ID, 10*time.Second, false, nil); v.State != model.Cancelled {
		t.Fatal(v.State)
	}
}
