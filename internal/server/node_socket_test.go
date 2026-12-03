package server_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
	"github.com/mr-wheelkers/daleq/internal/suptest"
)

// A node in its own "process" (here a goroutine with its own client) runs jobs for a coordinator over the socket.
func TestNodeOverTheSocket(t *testing.T) {
	root, err := os.MkdirTemp("", "tn")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	p := store.Paths{Root: root}
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	launch := func(p store.Paths, id string) (int, error) {
		go suptest.Run(p, id, supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 200 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second})
		return os.Getpid(), nil
	}
	d, err := server.New(p, server.Config{PollMillis: 30, NoLocalNode: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	l, err := d.Serve(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	d.Start()
	defer d.Stop()

	cl := client.Client{Paths: p}
	agent := &server.NodeAgent{Paths: p, Info: server.NodeInfo{ID: "remote-ish", OS: "test", Arch: "x"}, Launch: launch,
		Coord: client.Coordinator{Client: cl}, Every: 30 * time.Millisecond}
	stop := make(chan struct{})
	defer close(stop)
	go agent.Run(stop)

	res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &model.Request{Cmd: "echo over the wire", Cwd: root, Key: "-"}})
	if err != nil {
		t.Fatal(err)
	}
	v, err := cl.WaitFor(res.Job.ID, 20*time.Second, false, nil)
	if err != nil || v.State != model.Succeeded || v.Node != "remote-ish" {
		t.Fatalf("%v %s %q", err, v.State, v.Node)
	}
	nodes, err := cl.Call(server.Request{Op: server.OpNodes})
	if err != nil || len(nodes.Nodes) != 1 || nodes.Nodes[0].ID != "remote-ish" {
		t.Fatalf("%v %+v", err, nodes.Nodes)
	}
}
