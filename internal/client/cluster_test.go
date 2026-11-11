package client_test

import (
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
)

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func inProcess(paths store.Paths, id string) (int, error) {
	go func() {
		opt := supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 300 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second}
		_ = supervisor.Run(paths, id, opt)
	}()
	return os.Getpid(), nil
}

// A coordinator and a node with homes of their own talk over HTTPS with mutual TLS: the node joins with a token,
// syncs with its certificate, runs a job submitted on its machine, and its output and outcome reach the
// coordinator. Impostors are refused.
func TestClusterOverHTTPS(t *testing.T) {
	addr := freeAddr(t)
	coord := store.Paths{Root: t.TempDir()}
	ccfg, err := cluster.Init(coord, "boss", addr, addr)
	if err != nil {
		t.Fatal(err)
	}
	d, err := server.New(coord, server.Config{NoLocalNode: true, PollMillis: 30}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	d.NodeID = "boss"
	tlsCfg, err := cluster.ServerTLS(coord)
	if err != nil {
		t.Fatal(err)
	}
	hl, err := d.ServeHTTPS(addr, tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer hl.Close()
	d.Start()
	defer d.Stop()

	// A wrong fingerprint never gets the token across.
	node := store.Paths{Root: t.TempDir()}
	tok, _, err := cluster.NewToken(coord, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cluster.Join(node, addr, tok, strings.Repeat("0", 64), "worker"); err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatalf("joined with a wrong CA fingerprint: %v", err)
	}
	if err := cluster.Join(node, addr, tok, ccfg.CAFingerprint, "worker"); err != nil {
		t.Fatal(err)
	}
	// The token works once.
	other := store.Paths{Root: t.TempDir()}
	if err := cluster.Join(other, addr, tok, ccfg.CAFingerprint, "second"); err == nil {
		t.Fatal("a used token worked again")
	}
	// A new token cannot take an id the cluster has: the coordinator's or a member's.
	tok2, _, err := cluster.NewToken(coord, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"boss", "worker"} {
		if err := cluster.Join(store.Paths{Root: t.TempDir()}, addr, tok2, ccfg.CAFingerprint, id); err == nil || !strings.Contains(err.Error(), "already in this cluster") {
			t.Fatalf("joined as %s: %v", id, err)
		}
	}

	cl, err := client.ForHome(node, false)
	if err != nil || cl.Remote == nil {
		t.Fatalf("node client: %v %+v", err, cl.Remote)
	}
	ntls, _ := cluster.ClientTLS(node)
	agent := &server.NodeAgent{Paths: node, Launch: inProcess, Every: 30 * time.Millisecond,
		Info:  server.NodeInfo{ID: "worker", OS: "test", Arch: "x", CPUBudget: 4, IOSlots: 4, Home: node.HomeID()},
		Coord: client.Coordinator{Client: client.Client{Paths: node, Remote: client.NewRemote(addr, ntls)}}}
	stop := make(chan struct{})
	defer close(stop)
	go agent.Run(stop)

	res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &model.Request{Cmd: "echo over the wire; echo bye", Cwd: t.TempDir(), Key: "-"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Job.Request.Origin != "worker" || !res.Job.Request.Prepared {
		t.Fatalf("origin %q, prepared on the submitting machine: %v", res.Job.Request.Origin, res.Job.Request.Prepared)
	}
	res, err = cl.Call(server.Request{Op: server.OpWait, Ref: res.Job.ID, MaxWaitSec: 20})
	if err != nil {
		t.Fatal(err)
	}
	v := res.Job
	if v.State != model.Succeeded || v.Node != "worker" || !strings.Contains(v.Tail, "over the wire") {
		t.Fatalf("%s on %q, tail %q", v.State, v.Node, v.Tail)
	}

	// A node cannot sync as another node.
	_, err = cl.Call(server.Request{Op: server.OpSync, Sync: &server.SyncRequest{Node: server.NodeInfo{ID: "boss"}}})
	if err == nil || !strings.Contains(err.Error(), "only sync as itself") {
		t.Fatalf("synced as someone else: %v", err)
	}
	// Housekeeping stays local.
	if _, err := cl.Call(server.Request{Op: server.OpPrune}); err == nil {
		t.Fatal("prune over the network")
	}
	// A removed node is refused.
	if err := cluster.Deny(coord, "worker"); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Call(server.Request{Op: server.OpList}); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("removed node still served: %v", err)
	}
}
