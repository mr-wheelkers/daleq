package server

import (
	"reflect"
	"testing"
)

// The address nodes joined with comes first, and addresses that mean nothing on another machine (link-local with an
// interface zone, loopback) are left out.
func TestPeersPutTheJoinedAddressFirst(t *testing.T) {
	d := &Daemon{ClusterPort: "7797", ClusterAddr: "192.0.2.10:7797",
		nodes: map[string]*nodeState{
			"mac": {info: NodeInfo{Hostname: "Mac.local"}},
			"win": {info: NodeInfo{Hostname: "WIN"}},
			"lo":  {info: NodeInfo{Hostname: ""}},
		},
		peerAddrs: map[string]string{"mac": "fe80::1%en0", "win": "192.0.2.20", "lo": "127.0.0.1"},
	}
	want := []string{"192.0.2.10:7797", "192.0.2.20:7797", "Mac.local:7797", "WIN:7797"}
	if got := d.peersLocked(); !reflect.DeepEqual(got, want) {
		t.Fatalf("peers %v, want %v", got, want)
	}
}
