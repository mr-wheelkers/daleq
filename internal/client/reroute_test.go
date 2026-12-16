package client_test

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// A node whose saved coordinator address leads nowhere (a name that stopped resolving, an address given to
// something else) still gets its commands through: the client tries the other addresses the node knows, and takes
// the one that answers with the cluster's certificate.
func TestNodeCommandsFindTheCoordinatorAtAnotherKnownAddress(t *testing.T) {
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

	node := store.Paths{Root: t.TempDir()}
	tok, _, err := cluster.NewToken(coord, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cluster.Join(node, addr, tok, ccfg.CAFingerprint, "worker"); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteJSON(node.Config(), server.Config{Discovery: "off"}); err != nil {
		t.Fatal(err)
	}
	// The node followed the coordinator to a name that no longer leads anywhere, and joined under another dead one.
	dead, dead2 := freeAddr(t), freeAddr(t)
	ncfg, err := cluster.Load(node)
	if err != nil {
		t.Fatal(err)
	}
	ncfg.Coordinator, ncfg.Joined = dead, dead2
	if err := cluster.Save(node, ncfg); err != nil {
		t.Fatal(err)
	}

	// Nothing else known: the command fails, and says the coordinator is out of reach.
	cl, err := client.ForHome(node, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Call(server.Request{Op: server.OpList}); err == nil {
		t.Fatal("a call got through to nowhere")
	}

	// The members' addresses the daemon saved include the coordinator's: the call goes there.
	if err := cluster.SavePeers(node, []string{dead2, addr}); err != nil {
		t.Fatal(err)
	}
	cl, err = client.ForHome(node, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Call(server.Request{Op: server.OpList}); err != nil {
		t.Fatalf("list: %v", err)
	}
	if cl.Remote.Addr() != addr {
		t.Fatalf("the client points at %s, not at %s", cl.Remote.Addr(), addr)
	}

	// A blob too (a job's inputs, an update's binary), from a client that starts at the dead address.
	sha, _, err := blob.In(coord.Root).Put(strings.NewReader("a blob"), "")
	if err != nil {
		t.Fatal(err)
	}
	cl, _ = client.ForHome(node, false)
	rc, err := cl.Blob(sha)
	if err != nil {
		t.Fatalf("blob: %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "a blob" {
		t.Fatalf("%q", got)
	}
	// The saved address is the daemon's to change, not a command's.
	if after, _ := cluster.Load(node); after.Coordinator != dead {
		t.Fatalf("a command rewrote cluster.json: %s", after.Coordinator)
	}
}
