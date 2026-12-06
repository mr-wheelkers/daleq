package server

import (
	"testing"

	"github.com/mr-wheelkers/daleq/internal/store"
)

// A node is told to update only what the user agreed to on the coordinator: the nodes the offer names, which run
// another version, with the checksum of the binary for their platform.
func TestSyncHandsNamedNodesTheUpdate(t *testing.T) {
	d := newDaemonWith(t, Config{}, func(d *Daemon) { d.NodeID = "coord" })
	node := func(id, os, arch, version string) SyncRequest {
		return SyncRequest{Node: NodeInfo{ID: id, OS: os, Arch: arch, Version: version}}
	}
	if o := d.Sync(node("mac", "darwin", "arm64", "1.0.0")).Update; o != nil {
		t.Fatalf("an update nobody asked for: %+v", o)
	}
	for _, bad := range []UpdateOffer{{ID: "u1", Tag: "latest"}, {ID: "u1", Tag: "v1.1.0/../x"}, {Tag: "v1.1.0"}} {
		if err := d.SetUpdate(&bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	offer := UpdateOffer{ID: "u1", Tag: "v1.1.0", Nodes: []string{"mac", "fedora", "old", "coord", "bsd"},
		Sums: map[string]string{"daleq_darwin_arm64": "aa", "daleq_linux_amd64": "bb", "daleq_windows_amd64.exe": "cc"}}
	if err := d.SetUpdate(&offer); err != nil {
		t.Fatal(err)
	}
	if o := d.Sync(node("mac", "darwin", "arm64", "1.0.0")).Update; o == nil || *o != (UpdateOrder{ID: "u1", Tag: "v1.1.0", SHA256: "aa"}) {
		t.Errorf("mac: %+v", o)
	}
	if o := d.Sync(node("fedora", "linux", "amd64", "0.3.0")).Update; o == nil || o.SHA256 != "bb" {
		t.Errorf("fedora: %+v", o)
	}
	for _, r := range []SyncRequest{
		node("old", "linux", "amd64", "1.1.0"),     // runs it already
		node("pc", "windows", "amd64", "1.0.0"),    // not named
		node("coord", "windows", "amd64", "1.0.0"), // the coordinator's own node: the command updates this machine
		node("bsd", "freebsd", "amd64", "1.0.0"),   // the release has no binary for it
		node("mac", "darwin", "arm64", "1.1.0"),    // updated meanwhile
	} {
		if o := d.Sync(r).Update; o != nil {
			t.Errorf("%s (%s, %s) was told to update: %+v", r.Node.ID, r.Node.OS, r.Node.Version, o)
		}
	}

	// What a node says about the order is what `daleq cluster update` reads.
	r := node("fedora", "linux", "amd64", "0.3.0")
	r.Update = &UpdateReport{ID: "u1", Tag: "v1.1.0", State: UpdateFailed, Error: "cannot write next to the binary"}
	d.Sync(r)
	d.Sync(node("fedora", "linux", "amd64", "0.3.0")) // a sync without news keeps the last
	found := false
	for _, n := range d.Nodes() {
		if n.ID == "fedora" {
			found = n.Update != nil && n.Update.State == UpdateFailed && n.Update.Error != "" && n.Version == "0.3.0"
		}
	}
	if !found {
		t.Errorf("the node's report is not in the node list: %+v", d.Nodes())
	}

	if err := d.SetUpdate(&UpdateOffer{}); err != nil {
		t.Fatal(err)
	}
	if o := d.Sync(node("fedora", "linux", "amd64", "0.3.0")).Update; o != nil {
		t.Errorf("a withdrawn offer was handed out: %+v", o)
	}
}

// The node's side: an order reaches Update, and UpdateReport's news travels with the next sync.
func TestNodeAgentPassesUpdateOrdersOn(t *testing.T) {
	d := newDaemonWith(t, Config{NoLocalNode: true}, func(d *Daemon) { d.NodeID = "coord" })
	if err := d.SetUpdate(&UpdateOffer{ID: "u7", Tag: "v9.9.9", Nodes: []string{"n1"}, Sums: map[string]string{"daleq_linux_amd64": "bb"}}); err != nil {
		t.Fatal(err)
	}
	var got []UpdateOrder
	var news *UpdateReport
	a := &NodeAgent{Paths: store.Paths{Root: t.TempDir()}, Info: NodeInfo{ID: "n1", OS: "linux", Arch: "amd64", Version: "1.0.0"},
		Launch: inProcess, Coord: direct{d},
		Update:       func(o UpdateOrder) { got = append(got, o) },
		UpdateReport: func() *UpdateReport { return news }}
	a.SyncOnce()
	if len(got) != 1 || got[0] != (UpdateOrder{ID: "u7", Tag: "v9.9.9", SHA256: "bb"}) {
		t.Fatalf("%+v", got)
	}
	news = &UpdateReport{ID: "u7", Tag: "v9.9.9", State: UpdateRefused, Error: "off"}
	a.SyncOnce()
	if n := d.Nodes(); len(n) != 1 || n[0].Update == nil || n[0].Update.State != UpdateRefused {
		t.Fatalf("%+v", n)
	}
	// A node that ignores orders (the coordinator's own, an older daleq) is not broken by one.
	b := &NodeAgent{Paths: store.Paths{Root: t.TempDir()}, Info: NodeInfo{ID: "n1", OS: "linux", Arch: "amd64", Version: "1.0.0"},
		Launch: inProcess, Coord: direct{d}}
	b.SyncOnce()
}
