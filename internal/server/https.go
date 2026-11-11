package server

// The coordinator's network side (PLAN phase 4, step 2): HTTPS with mutual TLS next to the unix socket. Three
// endpoints:
//
//	POST /v1/join    a node's first call, with a one-time token and a certificate request; no client cert yet
//	POST /v1/rpc     any other call: the same Request/Response as the socket, from a certificate the cluster CA signed
//	/v1/blobs/SHA    the blob store (HEAD, GET, PUT), from a cluster certificate
//
// A node may only sync as itself (the certificate's name), removed and replaced certificates are refused, and a
// few housekeeping ops stay local to the coordinator's machine. Otherwise every member is trusted alike: any node
// certificate can submit, cancel and read any job (SECURITY.md).
//
// Limits: request headers within 10 s; a request body may not stall for longer than bodyIdle; a join must arrive
// within joinReadTimeout, and each address gets joinBurst attempts, one more every joinEvery; a blob is at most
// max_blob_mb.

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
	"sync"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/model"
)

// maxRPCBytes bounds one request body (log chunks of several jobs fit easily).
const maxRPCBytes = 64 << 20

// localOnly ops are refused over the network.
var localOnly = map[Op]bool{OpPrune: true, OpMove: true}

// Timeouts and the join rate limit.
var (
	bodyIdle        = time.Minute      // the longest a request body may stall
	joinReadTimeout = 30 * time.Second // a join request, body included
	joinBurst       = 5.0              // join attempts an address may make at once
	joinEvery       = 12 * time.Second // and one more after each of these
)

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
	srv := &http.Server{Handler: mux, TLSConfig: cfg, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 64 << 10,
		// No ReadTimeout: a blob upload may rightly take long. Handlers set read deadlines of their own instead.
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

// idleBody reads a request body with a read deadline that moves on with every read: a slow upload is fine, a
// stalled one is cut off after bodyIdle.
type idleBody struct {
	rc *http.ResponseController
	r  io.Reader
}

func (b idleBody) Read(p []byte) (int, error) {
	_ = b.rc.SetReadDeadline(time.Now().Add(bodyIdle))
	return b.r.Read(p)
}

// joinLimiter is a token bucket per remote address for the join endpoint, the one call that needs no certificate.
type joinLimiter struct {
	mu      sync.Mutex
	buckets map[string]*joinBucket
}

type joinBucket struct {
	tokens float64
	at     time.Time
}

func (l *joinLimiter) allow(host string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*joinBucket{}
	}
	if len(l.buckets) > 4096 { // forget addresses whose buckets have long refilled
		for h, b := range l.buckets {
			if now.Sub(b.at) > time.Duration(joinBurst)*joinEvery {
				delete(l.buckets, h)
			}
		}
	}
	b := l.buckets[host]
	if b == nil {
		b = &joinBucket{tokens: joinBurst, at: now}
		l.buckets[host] = b
	}
	b.tokens = min(joinBurst, b.tokens+float64(now.Sub(b.at))/float64(joinEvery))
	b.at = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// knownNode reports whether a node id is this coordinator's or one that has synced: a join may not take it.
func (d *Daemon) knownNode(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return id == d.NodeID || d.nodes[id] != nil
}

func (d *Daemon) httpJoin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !d.joins.allow(host, time.Now()) {
		d.Logf("join refused from %s: too many attempts", r.RemoteAddr)
		w.Header().Set("Retry-After", fmt.Sprint(int(joinEvery.Seconds())))
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many join attempts from this address; try again in a minute"})
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(joinReadTimeout))
	var req cluster.JoinRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := cluster.Admit(d.Paths, req, d.knownNode)
	if err != nil {
		d.Logf("join refused for %q from %s: %v", req.NodeID, r.RemoteAddr, err)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	d.Logf("node %s joined the cluster from %s", req.NodeID, r.RemoteAddr)
	writeJSON(w, http.StatusOK, res)
}

// moveBlobFor reports whether sha is the full state of a coordinator move that node may not have: only the
// target fetches it (it holds the CA key).
func (d *Daemon) moveBlobFor(sha, node string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.move != nil && d.move.blob == sha && node != d.move.target
}

// httpBlob serves the coordinator's blob store to cluster members: HEAD (do you have it?), GET and PUT. A PUT
// is checked against its name, so a blob can never be stored under the wrong hash.
func (d *Daemon) httpBlob(w http.ResponseWriter, r *http.Request) {
	node := cluster.PeerNode(r.TLS)
	if node == "" || cluster.Refused(d.Paths, cluster.PeerCert(r.TLS)) {
		http.Error(w, "a cluster certificate is required", http.StatusUnauthorized)
		return
	}
	sha := strings.TrimPrefix(r.URL.Path, "/v1/blobs/")
	if !blob.Valid(sha) {
		http.Error(w, "bad blob name", http.StatusBadRequest)
		return
	}
	if d.moveBlobFor(sha, node) {
		http.Error(w, "no such blob", http.StatusNotFound)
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
		limit := int64(d.Config.MaxBlobMB) << 20
		if r.ContentLength > limit {
			http.Error(w, fmt.Sprintf("blob larger than this coordinator's max_blob_mb (%d)", d.Config.MaxBlobMB), http.StatusRequestEntityTooLarge)
			return
		}
		body := idleBody{rc: http.NewResponseController(w), r: http.MaxBytesReader(w, r.Body, limit)}
		if _, _, err := store.Put(body, sha); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				http.Error(w, fmt.Sprintf("blob larger than this coordinator's max_blob_mb (%d)", d.Config.MaxBlobMB), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
	default:
		http.Error(w, "HEAD, GET or PUT", http.StatusMethodNotAllowed)
	}
}

// validSyncIDs checks the job ids a node sends: they name directories on the coordinator.
func validSyncIDs(s *SyncRequest) error {
	for _, r := range s.Running {
		if !model.ValidID(r.ID) {
			return fmt.Errorf("malformed job id %q", r.ID)
		}
	}
	for _, r := range s.Reports {
		if !model.ValidID(r.ID) {
			return fmt.Errorf("malformed job id %q", r.ID)
		}
	}
	return nil
}

func (d *Daemon) httpRPC(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code, msg string) {
		writeJSON(w, status, Response{Schema: model.SchemaVersion, Error: msg, Code: code})
	}
	if r.Method != http.MethodPost {
		fail(http.StatusMethodNotAllowed, "bad_request", "POST only")
		return
	}
	cert := cluster.PeerCert(r.TLS)
	if cert == nil {
		fail(http.StatusUnauthorized, "unauthorized", "a cluster certificate is required (daleq cluster join)")
		return
	}
	node := cert.Subject.CommonName
	if cluster.Refused(d.Paths, cert) {
		fail(http.StatusForbidden, "unauthorized", "this certificate of node "+node+" was removed from the cluster or replaced")
		return
	}
	var req Request
	body := idleBody{rc: http.NewResponseController(w), r: io.LimitReader(r.Body, maxRPCBytes)}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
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
	if req.Op == OpSync {
		if err := validSyncIDs(req.Sync); err != nil {
			fail(http.StatusBadRequest, "bad_request", err.Error())
			return
		}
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
