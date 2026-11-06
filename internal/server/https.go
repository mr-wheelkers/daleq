package server

// The coordinator's network side (PLAN phase 4, step 2): HTTPS with mutual TLS next to the unix socket. Two
// endpoints:
//
//	POST /v1/join  a node's first call, with a one-time token and a certificate request; no client cert yet
//	POST /v1/rpc   any other call: the same Request/Response as the socket, from a certificate the cluster CA signed
//
// A node may only sync as itself (the certificate's name), removed nodes are refused, and a few housekeeping ops
// stay local to the coordinator's machine.

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/model"
)

// maxRPCBytes bounds one request body (log chunks of several jobs fit easily).
const maxRPCBytes = 64 << 20

// localOnly ops are refused over the network.
var localOnly = map[Op]bool{OpPrune: true, OpMove: true}

// ServeHTTPS listens on addr with the cluster's TLS config until the listener is closed.
func (d *Daemon) ServeHTTPS(addr string, cfg *tls.Config) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/join", d.httpJoin)
	mux.HandleFunc("/v1/rpc", d.httpRPC)
	mux.HandleFunc("/v1/blobs/", d.httpBlob)
	srv := &http.Server{Handler: mux, TLSConfig: cfg, ReadHeaderTimeout: 10 * time.Second,
		// Long polls (wait, lease) last up to 120 s; leave room for them and for big log chunks.
		WriteTimeout: 3 * time.Minute, IdleTimeout: 2 * time.Minute,
		ErrorLog: log.New(logWriter{d}, "https: ", 0)}
	go func() {
		if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			d.Logf("https: %v", err)
		}
	}()
	return ln, nil
}

// logWriter sends the HTTP server's own messages (TLS handshake failures) to the daemon log.
type logWriter struct{ d *Daemon }

func (w logWriter) Write(b []byte) (int, error) {
	w.d.Logf("%s", strings.TrimRight(string(b), "\n"))
	return len(b), nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (d *Daemon) httpJoin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	var req cluster.JoinRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := cluster.Admit(d.Paths, req)
	if err != nil {
		d.Logf("join refused for %q from %s: %v", req.NodeID, r.RemoteAddr, err)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	d.Logf("node %s joined the cluster from %s", req.NodeID, r.RemoteAddr)
	writeJSON(w, http.StatusOK, res)
}

// maxBlobBytes bounds one uploaded blob.
const maxBlobBytes = 4 << 30

// httpBlob serves the coordinator's blob store to cluster members: HEAD (do you have it?), GET and PUT. A PUT
// is checked against its name, so a blob can never be stored under the wrong hash.
func (d *Daemon) httpBlob(w http.ResponseWriter, r *http.Request) {
	node := cluster.PeerNode(r.TLS)
	if node == "" || cluster.Denied(d.Paths, node) {
		http.Error(w, "a cluster certificate is required", http.StatusUnauthorized)
		return
	}
	sha := strings.TrimPrefix(r.URL.Path, "/v1/blobs/")
	if !blob.Valid(sha) {
		http.Error(w, "bad blob name", http.StatusBadRequest)
		return
	}
	store := blob.In(d.Paths.Root)
	switch r.Method {
	case http.MethodHead:
		if !store.Has(sha) {
			w.WriteHeader(http.StatusNotFound)
		}
	case http.MethodGet:
		f, err := store.Open(sha)
		if err != nil {
			http.Error(w, "no such blob", http.StatusNotFound)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		if _, err := io.Copy(w, f); err == nil {
			d.blobFetched(sha)
		}
	case http.MethodPut:
		if _, _, err := store.Put(io.LimitReader(r.Body, maxBlobBytes), sha); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	default:
		http.Error(w, "HEAD, GET or PUT", http.StatusMethodNotAllowed)
	}
}

func (d *Daemon) httpRPC(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code, msg string) {
		writeJSON(w, status, Response{Schema: model.SchemaVersion, Error: msg, Code: code})
	}
	if r.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "bad_request", "POST only")
		return
	}
	node := cluster.PeerNode(r.TLS)
	if node == "" {
		fail(http.StatusUnauthorized, "unauthorized", "a cluster certificate is required (daleq cluster join)")
		return
	}
	if cluster.Denied(d.Paths, node) {
		fail(http.StatusForbidden, "unauthorized", "node "+node+" was removed from this cluster")
		return
	}
	var req Request
	if err := json.NewDecoder(io.LimitReader(r.Body, maxRPCBytes)).Decode(&req); err != nil {
		fail(http.StatusBadRequest, "bad_request", "bad request: "+err.Error())
		return
	}
	if localOnly[req.Op] {
		fail(http.StatusForbidden, "bad_request", fmt.Sprintf("%s only runs on the coordinator's machine", req.Op))
		return
	}
	d.notePeer(node, r.RemoteAddr)
	if to := d.MovedTo(); to != "" && req.Op != OpSync {
		fail(http.StatusMisdirectedRequest, "moved", to)
		return
	}
	if req.Op == OpSync && (req.Sync == nil || req.Sync.Node.ID != node) {
		fail(http.StatusForbidden, "bad_request", "a node may only sync as itself ("+node+")")
		return
	}
	// The certificate says where a call comes from; a caller cannot claim another machine.
	if req.Job != nil {
		req.Job.Origin = node
	}
	if req.LeaseReq != nil {
		req.LeaseReq.Origin = node
	}
	writeJSON(w, http.StatusOK, d.Handle(req))
}
