// Package cluster holds a daleq cluster's identity: who coordinates, this machine's role and node id, and the
// small certificate authority that ties the machines together.
//
// `daleq cluster init` makes the coordinator: an ECDSA P-256 CA, a server certificate for the coordinator, and
// one-time join tokens. `daleq cluster join` on another machine makes a key and a certificate request, sends it
// with a token over TLS pinned to the CA's fingerprint, and gets back a client certificate. From then on every
// call between them is mutual TLS: the coordinator only talks to certificates its CA signed, and a node only
// trusts a server certificate its CA signed for serving. Hostnames are not checked (addresses change; trust is the
// pinned CA), but key usages are, so a node's certificate can never pose as the coordinator.
//
// Everything lives in <home>/cluster: cluster.json (role, addresses, node id, CA fingerprint), ca.pem, and per role
// ca.key + server.pem/key + tokens.json + members.json + revoked.json + denied.json (coordinator) or node.pem/key (node). Without cluster.json,
// daleq is the single-machine daemon it always was.
package cluster

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Roles of a machine in a cluster.
const (
	Coordinator = "coordinator"
	Node        = "node"
)

// DefaultPort is where a coordinator listens unless told otherwise.
const DefaultPort = 7787

// Config is cluster.json.
type Config struct {
	Role        string `json:"role"`
	NodeID      string `json:"node_id"`
	Coordinator string `json:"coordinator"` // host:port nodes and clients dial
	// Joined is the address this node joined with. It is not rewritten when the node finds the coordinator under
	// another name while looking for it, so the node and its clients try it again first.
	Joined        string `json:"joined,omitempty"`
	Listen        string `json:"listen,omitempty"` // coordinator: the address it listens on
	CAFingerprint string `json:"ca_fingerprint"`
}

// Dir is the cluster directory of a home.
func Dir(p store.Paths) string { return filepath.Join(p.Root, "cluster") }

func file(p store.Paths, name string) string { return filepath.Join(Dir(p), name) }

// ErrNoCluster means this home is not part of a cluster.
var ErrNoCluster = errors.New("not part of a cluster")

// Load reads cluster.json; ErrNoCluster when there is none.
func Load(p store.Paths) (Config, error) {
	var c Config
	err := store.ReadJSON(file(p, "cluster.json"), &c)
	if errors.Is(err, os.ErrNotExist) {
		return c, ErrNoCluster
	}
	return c, err
}

// Save writes cluster.json.
func Save(p store.Paths, c Config) error {
	if err := os.MkdirAll(Dir(p), 0o700); err != nil {
		return err
	}
	return store.WriteJSON(file(p, "cluster.json"), c)
}

// Fingerprint is the hex SHA-256 of a certificate's DER bytes.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// --- coordinator side ---

// Init makes this home a cluster's coordinator: a CA, a server certificate and cluster.json. advertise is the
// host (or host:port) other machines dial; it only goes into cluster.json and the join command.
func Init(p store.Paths, nodeID, listen, advertise string) (Config, error) {
	if _, err := Load(p); err == nil {
		return Config{}, fmt.Errorf("%s is already part of a cluster (%s)", p.Root, file(p, "cluster.json"))
	}
	if listen == "" {
		listen = fmt.Sprintf(":%d", DefaultPort)
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return Config{}, fmt.Errorf("listen address %q: %w", listen, err)
	}
	if advertise == "" {
		advertise, _ = os.Hostname()
	}
	if _, _, err := net.SplitHostPort(advertise); err != nil {
		advertise = net.JoinHostPort(advertise, port)
	}
	if err := os.MkdirAll(Dir(p), 0o700); err != nil {
		return Config{}, err
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Config{}, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "daleq cluster CA " + nodeID},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(20, 0, 0),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true,
		MaxPathLenZero: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return Config{}, err
	}
	if err := writeCert(file(p, "ca.pem"), caDER); err != nil {
		return Config{}, err
	}
	if err := writeKey(file(p, "ca.key"), caKey); err != nil {
		return Config{}, err
	}
	if err := issueServer(p, nodeID); err != nil {
		return Config{}, err
	}
	c := Config{Role: Coordinator, NodeID: nodeID, Coordinator: advertise, Listen: listen, CAFingerprint: Fingerprint(caDER)}
	return c, Save(p, c)
}

// issueServer signs a serving certificate for the coordinator with the cluster CA.
// IssueServer (re)makes the coordinator's serving certificate; it needs the CA key.
func IssueServer(p store.Paths, nodeID string) error { return issueServer(p, nodeID) }

func issueServer(p store.Paths, nodeID string) error {
	ca, caKey, err := loadCA(p)
	if err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: nodeID},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{nodeID, "localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	if err := writeCert(file(p, "server.pem"), der); err != nil {
		return err
	}
	return writeKey(file(p, "server.key"), key)
}

func loadCA(p store.Paths) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	ca, err := readCert(file(p, "ca.pem"))
	if err != nil {
		return nil, nil, err
	}
	key, err := readKey(file(p, "ca.key"))
	if err != nil {
		return nil, nil, fmt.Errorf("the CA key is only on the coordinator: %w", err)
	}
	return ca, key, nil
}

type token struct {
	Hash    string    `json:"hash"`
	Expires time.Time `json:"expires"`
	// Node, when set, is the only id the token admits, and it replaces that node's certificate (re-admit).
	Node string `json:"node,omitempty"`
}

// admitMu and admit.lock serialize everything that reads and rewrites the coordinator's membership files
// (tokens.json, members.json, revoked.json, denied.json): the daemon admits nodes while `daleq cluster token` and
// `cluster remove` run as other processes.
var admitMu sync.Mutex

func withLock(p store.Paths, fn func() error) error {
	admitMu.Lock()
	defer admitMu.Unlock()
	if err := os.MkdirAll(Dir(p), 0o700); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		release, err := proc.HoldLock(file(p, "admit.lock"))
		if err == nil {
			defer release()
			return fn()
		}
		if !errors.Is(err, proc.ErrLocked) || time.Now().After(deadline) {
			return fmt.Errorf("cluster membership lock: %w", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// NewToken makes a one-time join token, valid for ttl. Only its hash is kept. With node set, the token admits
// only that id and replaces the node's certificate: for a machine that lost its key or was removed.
func NewToken(p store.Paths, ttl time.Duration, node string) (string, time.Time, error) {
	if node != "" && !validNodeID(node) {
		return "", time.Time{}, fmt.Errorf("node id %q: use lower-case letters, digits, '-', '_' or '.'", node)
	}
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	t := hex.EncodeToString(b)
	exp := time.Now().Add(ttl)
	err := withLock(p, func() error {
		var tokens []token
		_ = store.ReadJSON(file(p, "tokens.json"), &tokens)
		now := time.Now()
		kept := tokens[:0]
		for _, x := range tokens {
			if x.Expires.After(now) {
				kept = append(kept, x)
			}
		}
		kept = append(kept, token{Hash: hashToken(t), Expires: exp, Node: node})
		return store.WriteJSON(file(p, "tokens.json"), kept)
	})
	return t, exp, err
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// ErrBadToken means a join token is unknown, used or expired.
var ErrBadToken = errors.New("join token is unknown, already used or expired (make a new one: daleq cluster token)")

// findToken looks a live join token up; call it under withLock.
func findToken(p store.Paths, t string) (token, error) {
	var tokens []token
	if err := store.ReadJSON(file(p, "tokens.json"), &tokens); err != nil {
		return token{}, ErrBadToken
	}
	h := hashToken(t)
	for _, x := range tokens {
		if subtle.ConstantTimeCompare([]byte(x.Hash), []byte(h)) == 1 {
			if x.Expires.Before(time.Now()) {
				return token{}, ErrBadToken
			}
			return x, nil
		}
	}
	return token{}, ErrBadToken
}

// consumeToken uses a join token up; call it under withLock.
func consumeToken(p store.Paths, t string) error {
	var tokens []token
	if err := store.ReadJSON(file(p, "tokens.json"), &tokens); err != nil {
		return ErrBadToken
	}
	h := hashToken(t)
	for i, x := range tokens {
		if subtle.ConstantTimeCompare([]byte(x.Hash), []byte(h)) == 1 {
			tokens = append(tokens[:i], tokens[i+1:]...)
			return store.WriteJSON(file(p, "tokens.json"), tokens)
		}
	}
	return ErrBadToken
}

// Member is a node certificate the coordinator signed (members.json).
type Member struct {
	ID          string    `json:"id"`
	Serial      string    `json:"serial"` // hex
	Fingerprint string    `json:"fingerprint"`
	Issued      time.Time `json:"issued"`
	Revoked     bool      `json:"revoked,omitempty"`
}

// Members lists the node certificates this coordinator signed, revoked ones included.
func Members(p store.Paths) []Member {
	var out []Member
	_ = store.ReadJSON(file(p, "members.json"), &out)
	return out
}

func serialHex(n *big.Int) string { return n.Text(16) }

// JoinRequest is what a joining node sends.
type JoinRequest struct {
	Token  string `json:"token"`
	NodeID string `json:"node_id"`
	CSR    []byte `json:"csr"` // PEM
}

// JoinResponse is the coordinator's answer: the node's certificate and the CA.
type JoinResponse struct {
	Cert []byte `json:"cert"` // PEM
	CA   []byte `json:"ca"`   // PEM
}

// validNodeID keeps node ids to what fits in a name and a path.
func validNodeID(id string) bool {
	if id == "" || len(id) > 63 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

// ErrIDTaken means a join asked for a node id the cluster already has.
var ErrIDTaken = errors.New("node id is already in this cluster")

// Admit is the coordinator's side of a join: it checks the token and the node id, uses the token up and signs the
// node's certificate request. The certificate's name is a node's whole identity, so an id the cluster already has
// (the coordinator's, a member's, a removed node's, or one taken reports true for) is refused unless the token was
// made for that id (daleq cluster token --for ID); such a re-admit revokes the id's earlier certificates. Admits
// are serialized, in this process and across processes, so a token works exactly once.
func Admit(p store.Paths, req JoinRequest, taken func(id string) bool) (JoinResponse, error) {
	if !validNodeID(req.NodeID) {
		return JoinResponse{}, fmt.Errorf("node id %q: use lower-case letters, digits, '-', '_' or '.'", req.NodeID)
	}
	csr, err := parseCSR(req.CSR)
	if err != nil {
		return JoinResponse{}, err
	}
	cfg, err := Load(p)
	if err != nil {
		return JoinResponse{}, err
	}
	var res JoinResponse
	err = withLock(p, func() error {
		tok, err := findToken(p, req.Token)
		if err != nil {
			return err
		}
		readmit := tok.Node != ""
		switch {
		case readmit && tok.Node != req.NodeID:
			return fmt.Errorf("this join token is for node %s, not %s", tok.Node, req.NodeID)
		case req.NodeID == cfg.NodeID:
			return fmt.Errorf("%w: %s is the coordinator's own id; join with another --id", ErrIDTaken, req.NodeID)
		case !readmit && Denied(p, req.NodeID):
			return fmt.Errorf("%w: node %s was removed; to let it back, run on the coordinator: daleq cluster token --for %s", ErrIDTaken, req.NodeID, req.NodeID)
		case !readmit && (memberKnown(p, req.NodeID) || (taken != nil && taken(req.NodeID))):
			return fmt.Errorf("%w: %s; join with another --id, or to replace that node's certificate run on the coordinator: daleq cluster token --for %s", ErrIDTaken, req.NodeID, req.NodeID)
		}
		if err := consumeToken(p, req.Token); err != nil {
			return err
		}
		res, err = sign(p, req.NodeID, csr, readmit)
		return err
	})
	return res, err
}

func parseCSR(data []byte) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no certificate request")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, err
	}
	return csr, nil
}

func memberKnown(p store.Paths, id string) bool {
	for _, m := range Members(p) {
		if m.ID == id && !m.Revoked {
			return true
		}
	}
	return false
}

// sign issues a node certificate and records it in members.json; call it under withLock. With replace, the id's
// earlier certificates are revoked and the id is no longer denied.
func sign(p store.Paths, id string, csr *x509.CertificateRequest, replace bool) (JoinResponse, error) {
	ca, caKey, err := loadCA(p)
	if err != nil {
		return JoinResponse{}, err
	}
	sn := serial()
	tmpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: id},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, csr.PublicKey, caKey)
	if err != nil {
		return JoinResponse{}, err
	}
	caPEM, err := os.ReadFile(file(p, "ca.pem"))
	if err != nil {
		return JoinResponse{}, err
	}
	members := Members(p)
	if replace {
		members = revokeLocked(p, members, id)
		if err := undeny(p, id); err != nil {
			return JoinResponse{}, err
		}
	}
	members = append(members, Member{ID: id, Serial: serialHex(sn), Fingerprint: Fingerprint(der), Issued: time.Now().UTC()})
	if err := store.WriteJSON(file(p, "members.json"), members); err != nil {
		return JoinResponse{}, err
	}
	return JoinResponse{Cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), CA: caPEM}, nil
}

// revokeLocked marks every certificate of id revoked and adds their serials to revoked.json.
func revokeLocked(p store.Paths, members []Member, id string) []Member {
	revoked := map[string]bool{}
	var list []string
	_ = store.ReadJSON(file(p, "revoked.json"), &list)
	for _, s := range list {
		revoked[s] = true
	}
	for i := range members {
		if members[i].ID == id && !members[i].Revoked {
			members[i].Revoked = true
			if !revoked[members[i].Serial] {
				revoked[members[i].Serial] = true
				list = append(list, members[i].Serial)
			}
		}
	}
	sort.Strings(list)
	_ = store.WriteJSON(file(p, "revoked.json"), list)
	return members
}

func undeny(p store.Paths, id string) error {
	var ids []string
	_ = store.ReadJSON(file(p, "denied.json"), &ids)
	kept := ids[:0]
	for _, x := range ids {
		if x != id {
			kept = append(kept, x)
		}
	}
	if len(kept) == len(ids) {
		return nil
	}
	return store.WriteJSON(file(p, "denied.json"), kept)
}

// Deny removes a node from the cluster: every certificate signed for it is revoked (by serial, so a second
// certificate under another name is not missed when it was issued for this id) and the name is refused, which
// also covers certificates issued before the coordinator kept members.json. It takes effect at once.
func Deny(p store.Paths, nodeID string) error {
	return withLock(p, func() error {
		members := revokeLocked(p, Members(p), nodeID)
		if err := store.WriteJSON(file(p, "members.json"), members); err != nil {
			return err
		}
		var ids []string
		_ = store.ReadJSON(file(p, "denied.json"), &ids)
		for _, id := range ids {
			if id == nodeID {
				return nil
			}
		}
		ids = append(ids, nodeID)
		sort.Strings(ids)
		return store.WriteJSON(file(p, "denied.json"), ids)
	})
}

// Denied reports whether a node's name was removed.
func Denied(p store.Paths, nodeID string) bool {
	var ids []string
	_ = store.ReadJSON(file(p, "denied.json"), &ids)
	for _, id := range ids {
		if id == nodeID {
			return true
		}
	}
	return false
}

// Refused reports whether a verified node certificate must be turned away: its name was removed, its serial
// was revoked, or the coordinator has signed certificates for its name and this is not one of the live ones (a
// re-admit replaced it). Certificates of names the coordinator has no record of (signed before members.json
// existed, or by an earlier coordinator) are judged by name alone.
func Refused(p store.Paths, cert *x509.Certificate) bool {
	if cert == nil {
		return true
	}
	id := cert.Subject.CommonName
	if Denied(p, id) {
		return true
	}
	sn := serialHex(cert.SerialNumber)
	var revoked []string
	_ = store.ReadJSON(file(p, "revoked.json"), &revoked)
	for _, s := range revoked {
		if s == sn {
			return true
		}
	}
	recorded := false
	for _, m := range Members(p) {
		if m.ID != id {
			continue
		}
		recorded = true
		if m.Serial == sn && !m.Revoked {
			return false
		}
	}
	return recorded
}

// ServerTLS is the coordinator's TLS config: its serving certificate, and client certificates checked against the
// cluster CA when given (the join endpoint is the only one that takes calls without one).
func ServerTLS(p store.Paths) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(file(p, "server.pem"), file(p, "server.key"))
	if err != nil {
		return nil, err
	}
	ca, err := readCert(file(p, "ca.pem"))
	if err != nil {
		return nil, err
	}
	// Send the CA along: a joining node checks its fingerprint before it trusts anything.
	cert.Certificate = append(cert.Certificate, ca.Raw)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &tls.Config{Certificates: []tls.Certificate{cert}, ClientCAs: pool,
		ClientAuth: tls.VerifyClientCertIfGiven, MinVersion: tls.VersionTLS13}, nil
}

// PeerNode is the node id of a verified client certificate, or "" when the caller showed none.
func PeerNode(cs *tls.ConnectionState) string {
	if c := PeerCert(cs); c != nil {
		return c.Subject.CommonName
	}
	return ""
}

// PeerCert is the caller's verified client certificate, or nil.
func PeerCert(cs *tls.ConnectionState) *x509.Certificate {
	if cs == nil || len(cs.VerifiedChains) == 0 || len(cs.VerifiedChains[0]) == 0 {
		return nil
	}
	return cs.VerifiedChains[0][0]
}

// BackupCA copies the CA certificate and key to dir (needed to recover the coordinator role on another machine
// with move-coordinator --force).
func BackupCA(p store.Paths, dir string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var out []string
	for _, name := range []string{"ca.pem", "ca.key"} {
		data, err := os.ReadFile(file(p, name))
		if err != nil {
			return nil, err
		}
		dst := filepath.Join(dir, "daleq-"+name)
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return nil, err
		}
		out = append(out, dst)
	}
	return out, nil
}

// --- node side ---

// ClientTLS is a node's TLS config: its certificate, and a coordinator certificate accepted only when the cluster
// CA signed it for serving.
func ClientTLS(p store.Paths) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(file(p, "node.pem"), file(p, "node.key"))
	if err != nil {
		return nil, err
	}
	pool, err := caPool(p)
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13,
		InsecureSkipVerify: true, // replaced by verifyServer: CA and key usage, not hostname
		VerifyConnection:   func(cs tls.ConnectionState) error { return verifyServer(cs, pool) }}, nil
}

// CoordinatorTLS is the TLS config the coordinator's own CLI uses to reach itself over HTTPS (tests, status).
func CoordinatorTLS(p store.Paths) (*tls.Config, error) {
	pool, err := caPool(p)
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error { return verifyServer(cs, pool) }}, nil
}

func verifyServer(cs tls.ConnectionState, pool *x509.CertPool) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("coordinator sent no certificate")
	}
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	if err != nil {
		return fmt.Errorf("coordinator certificate is not from this cluster: %w", err)
	}
	return nil
}

func caPool(p store.Paths) (*x509.CertPool, error) {
	ca, err := readCert(file(p, "ca.pem"))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pool, nil
}

// PrepareJoin makes this node's key and certificate request.
func PrepareJoin(p store.Paths, nodeID string) ([]byte, error) {
	if !validNodeID(nodeID) {
		return nil, fmt.Errorf("node id %q: use lower-case letters, digits, '-', '_' or '.'", nodeID)
	}
	if err := os.MkdirAll(Dir(p), 0o700); err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := writeKey(file(p, "node.key"), key); err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: nodeID}}, key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// PinnedTLS is the TLS config for the join call: no client certificate yet, and the coordinator must chain to a
// CA with the given fingerprint (it comes with the join command, so the token never goes to an impostor).
func PinnedTLS(fingerprint string) *tls.Config {
	want := strings.ToLower(strings.TrimSpace(fingerprint))
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			for _, c := range cs.PeerCertificates {
				if Fingerprint(c.Raw) == want {
					pool := x509.NewCertPool()
					pool.AddCert(c)
					return verifyServer(cs, pool)
				}
			}
			return errors.New("the coordinator's CA does not match the fingerprint in the join command")
		}}
}

// CompleteJoin stores what the coordinator sent and writes cluster.json for a node.
func CompleteJoin(p store.Paths, res JoinResponse, nodeID, coordinator, fingerprint string) error {
	block, _ := pem.Decode(res.CA)
	if block == nil || Fingerprint(block.Bytes) != strings.ToLower(fingerprint) {
		return errors.New("the CA sent back does not match the fingerprint")
	}
	if err := os.WriteFile(file(p, "ca.pem"), res.CA, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(file(p, "node.pem"), res.Cert, 0o644); err != nil {
		return err
	}
	if _, err := tls.LoadX509KeyPair(file(p, "node.pem"), file(p, "node.key")); err != nil {
		return fmt.Errorf("certificate does not match the key: %w", err)
	}
	return Save(p, Config{Role: Node, NodeID: nodeID, Coordinator: coordinator, Joined: coordinator, CAFingerprint: strings.ToLower(fingerprint)})
}

// Leave forgets this home's cluster membership, with the state snapshot and peer list it kept (the coordinator
// should also `cluster remove` the node).
func Leave(p store.Paths) error {
	for _, name := range []string{"cluster.json", "node.pem", "node.key", "state.tgz", "peers.json"} {
		if err := os.Remove(file(p, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// --- helpers ---

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

func writeCert(path string, der []byte) error {
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

func writeKey(path string, key *ecdsa.PrivateKey) error {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
}

func readCert(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s: no certificate", path)
	}
	return x509.ParseCertificate(block.Bytes)
}

func readKey(path string) (*ecdsa.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s: no key", path)
	}
	return x509.ParseECPrivateKey(block.Bytes)
}

// CAPEM returns the cluster CA certificate.
func CAPEM(p store.Paths) ([]byte, error) { return os.ReadFile(file(p, "ca.pem")) }

// Join makes this home a node of the cluster whose coordinator is at addr: it sends a certificate request with
// the one-time token over TLS pinned to the CA fingerprint, and stores the certificate it gets back.
func Join(paths store.Paths, addr, token, fingerprint, id string) error {
	if err := paths.Ensure(); err != nil {
		return err
	}
	csr, err := PrepareJoin(paths, id)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(JoinRequest{Token: token, NodeID: id, CSR: csr})
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: PinnedTLS(fingerprint)}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+addr+"/v1/join", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach the coordinator at %s: %w", addr, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(res.Body).Decode(&e)
		return fmt.Errorf("the coordinator refused: %s", e.Error)
	}
	var jr JoinResponse
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&jr); err != nil {
		return err
	}
	return CompleteJoin(paths, jr, id, addr, fingerprint)
}

// IssueNode signs a client certificate for this home's own node with the CA key it holds: a coordinator that
// hands its role on becomes a node of the new one without joining again.
func IssueNode(p store.Paths, nodeID string) error {
	ca, caKey, err := loadCA(p)
	if err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: nodeID},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	if err := writeCert(file(p, "node.pem"), der); err != nil {
		return err
	}
	return writeKey(file(p, "node.key"), key)
}

// InstallCAKey puts a backed-up CA key (from backup-ca) into this home, after checking it belongs to its CA.
func InstallCAKey(p store.Paths, keyFile string) error {
	key, err := readKey(keyFile)
	if err != nil {
		return err
	}
	ca, err := readCert(file(p, "ca.pem"))
	if err != nil {
		return err
	}
	pub, ok := ca.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return errors.New("that key is not this cluster's CA key")
	}
	return writeKey(file(p, "ca.key"), key)
}

// Peers are addresses where a coordinator of this cluster may be found: every member's, as the coordinator saw
// them. A node whose coordinator went quiet tries them; only a certificate the cluster CA signed for serving
// answers, so a wrong address costs nothing.
func SavePeers(p store.Paths, addrs []string) error {
	return store.WriteJSON(file(p, "peers.json"), addrs)
}

// LoadPeers reads the saved peers.
func LoadPeers(p store.Paths) []string {
	var out []string
	_ = store.ReadJSON(file(p, "peers.json"), &out)
	return out
}

// StateFile is where a node keeps the coordinator's last state snapshot (for move-coordinator --force).
func StateFile(p store.Paths) string { return file(p, "state.tgz") }
