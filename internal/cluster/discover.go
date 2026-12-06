package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"time"
)

// Finding the coordinator on the local network. A node knows its coordinator by the cluster's certificate
// authority, not by an address: the address is only where it was last found. When the coordinator's machine gets
// another address (a router's DHCP lease running out is enough), the node asks the local network "who coordinates
// the cluster with this CA?" and the coordinator answers with the port it serves on; where the answer came from is
// the address.
//
// The answer is a hint and nothing more. The node connects to it as it connects to any address of the coordinator,
// over TLS, and goes on only if the other side proves itself with a certificate of the cluster's CA. So a forged
// answer costs one failed connection. The direction of everything else stays as it is: nodes dial the coordinator,
// and nothing ever dials a node.
//
// The question is a UDP broadcast, so it reaches one local network (the machines behind one router), not a VPN or
// another subnet. There, give the coordinator a name that stays (daleq cluster init --advertise NAME).

type discoverMsg struct {
	Daleq   string `json:"daleq"`             // "find" or "here"
	Cluster string `json:"cluster"`           // the CA fingerprint
	Nonce   string `json:"nonce"`             // the answer repeats the question's
	Port    string `json:"port,omitempty"`    // here: the TCP port the coordinator serves on
	Node    string `json:"node,omitempty"`    // here: the coordinator's node id, for logs
	Version string `json:"version,omitempty"` // here: its daleq version
}

// ServeDiscovery answers "who coordinates cluster fingerprint?" on UDP port (the number of the cluster's TCP
// port), until stop is closed. It answers only a question that names this cluster's CA, with one small datagram
// to where the question came from.
func ServeDiscovery(listen, fingerprint, nodeID, version string, stop <-chan struct{}, logf func(string, ...any)) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	// Never wider than the cluster's own listener: a coordinator that serves this machine only is not announced
	// to the network.
	if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return nil
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: n})
	if err != nil {
		return err
	}
	go func() { <-stop; conn.Close() }()
	go func() {
		buf := make([]byte, 1500)
		var last time.Time
		for {
			size, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return // closed
			}
			var q discoverMsg
			if json.Unmarshal(buf[:size], &q) != nil || q.Daleq != "find" || q.Cluster != fingerprint || len(q.Nonce) > 64 {
				continue
			}
			reply, _ := json.Marshal(discoverMsg{Daleq: "here", Cluster: fingerprint, Nonce: q.Nonce, Port: port, Node: nodeID, Version: version})
			_, _ = conn.WriteToUDP(reply, from)
			if time.Since(last) > time.Minute {
				last = time.Now()
				logf("discovery: told %s where this cluster's coordinator is", from.IP)
			}
		}
	}()
	return nil
}

// broadcastAddrs are the addresses a question is sent to: every local network's broadcast address and the
// limited broadcast. extra adds more (tests: the loopback address, where broadcasts do not go).
func broadcastAddrs(extra []string) []net.IP {
	out := []net.IP{net.IPv4bcast}
	ifaces, _ := net.Interfaces()
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipn.IP.To4()
			if ip == nil || ip.IsLoopback() || (len(ipn.Mask) != net.IPv4len && len(ipn.Mask) != net.IPv6len) {
				continue
			}
			mask := ipn.Mask
			if len(mask) == net.IPv6len {
				mask = mask[12:]
			}
			b := make(net.IP, net.IPv4len)
			for i := range b {
				b[i] = ip[i] | ^mask[i]
			}
			out = append(out, b)
		}
	}
	for _, e := range extra {
		if ip := net.ParseIP(e).To4(); ip != nil {
			out = append(out, ip)
		}
	}
	return out
}

// DiscoverExtra are more addresses a question goes to, besides the broadcast ones (tests).
var DiscoverExtra []string

// Discover asks the local network for the coordinator of the cluster with this CA fingerprint and returns the
// addresses (host:port) that answered within wait, nearest answer first. port is the cluster's port. The caller
// connects to each as to any coordinator address: only the certificate says whether it is one.
func Discover(ctx context.Context, fingerprint string, port int, wait time.Duration) []string {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil
	}
	defer conn.Close()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	nonce := hex.EncodeToString(b)
	q, _ := json.Marshal(discoverMsg{Daleq: "find", Cluster: fingerprint, Nonce: nonce})
	for _, ip := range broadcastAddrs(DiscoverExtra) {
		_, _ = conn.WriteToUDP(q, &net.UDPAddr{IP: ip, Port: port})
	}
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetReadDeadline(deadline)
	var out []string
	seen := map[string]bool{}
	buf := make([]byte, 1500)
	for {
		size, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			return out
		}
		var r discoverMsg
		if json.Unmarshal(buf[:size], &r) != nil || r.Daleq != "here" || r.Cluster != fingerprint || r.Nonce != nonce {
			continue
		}
		if p, err := strconv.Atoi(strings.TrimSpace(r.Port)); err != nil || p <= 0 || p > 65535 {
			continue
		}
		addr := net.JoinHostPort(from.IP.String(), r.Port)
		if !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
}

// Port is the cluster port of a coordinator address (host:port), or the default.
func Port(addr string) int {
	if _, p, err := net.SplitHostPort(addr); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return n
		}
	}
	return DefaultPort
}
