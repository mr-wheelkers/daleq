// Package client talks to the daleq daemon, starting it when it is not running.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/claudeperm"
	"github.com/mr-wheelkers/daleq/internal/cluster"
	"github.com/mr-wheelkers/daleq/internal/fingerprint"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/pack"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/service"
	"github.com/mr-wheelkers/daleq/internal/snapshot"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Client sends requests to the daemon on Paths.Socket(), or, on a machine that joined a cluster, to the
// coordinator over HTTPS (Remote); the local daemon then only runs this machine's node.
type Client struct {
	Paths     store.Paths
	AutoStart bool // start `daleq serve` in the background when nobody answers
	Remote    *Remote
	// Cluster is set when this home is part of a cluster: submits then carry a snapshot of their source, so the
	// job can run on another machine.
	Cluster bool
	// Leases returns the agent leases this caller holds; every call carries them, which renews them. Without
	// it, DALEQ_LEASE (lease ids, comma-separated) is carried.
	Leases func() []string
}

// Remote is a coordinator on another machine.
type Remote struct {
	mu   sync.Mutex
	addr string // host:port
	// tried are the addresses this process already tried for the coordinator (Client.reroute).
	tried map[string]bool
	TLS   *tls.Config
	http  *http.Client // calls (sync, submit…): short requests that must never wait behind a transfer
	bulk  *http.Client // blob transfers, on connections of their own
}

// Addr is where the coordinator is.
func (r *Remote) Addr() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.addr
}

// SetAddr points at a coordinator that moved.
func (r *Remote) SetAddr(a string) {
	r.mu.Lock()
	r.addr = a
	r.mu.Unlock()
}

// ForHome is the client for a daleq home: over the local socket, or to the coordinator when this home joined a
// cluster as a node.
func ForHome(p store.Paths, autoStart bool) (Client, error) {
	c := Client{Paths: p, AutoStart: autoStart}
	cfg, err := cluster.Load(p)
	c.Cluster = err == nil
	if errors.Is(err, cluster.ErrNoCluster) || (err == nil && cfg.Role != cluster.Node) {
		return c, nil
	}
	if err != nil {
		return c, fmt.Errorf("cluster config: %w", err)
	}
	tlsCfg, err := cluster.ClientTLS(p)
	if err != nil {
		return c, fmt.Errorf("cluster certificate: %w", err)
	}
	c.Remote = NewRemote(cfg.Coordinator, tlsCfg)
	return c, nil
}

// NewRemote is a coordinator at addr reached with tlsCfg.
// Calls and blob transfers use separate connections: over one HTTP/2 connection a node's sync would queue
// behind a large upload on a slow link, miss its lease and get the node declared lost although it is healthy.
func NewRemote(addr string, tlsCfg *tls.Config) *Remote {
	dial := (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 15 * time.Second}).DialContext
	var bulkTLS *tls.Config
	if tlsCfg != nil {
		bulkTLS = tlsCfg.Clone()
		bulkTLS.NextProtos = nil
	}
	return &Remote{addr: addr, TLS: tlsCfg,
		http: &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg, ForceAttemptHTTP2: true,
			DialContext: dial, MaxIdleConnsPerHost: 4}},
		// HTTP/1.1 (no h2): each transfer has a TCP connection of its own.
		bulk: &http.Client{Transport: &http.Transport{TLSClientConfig: bulkTLS, ForceAttemptHTTP2: false,
			TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}, DialContext: dial,
			MaxIdleConnsPerHost: 2, ResponseHeaderTimeout: 2 * time.Minute}}}
}

// BlobStall is how long a blob transfer may make no progress before it is abandoned (and an upload retried).
var BlobStall = 60 * time.Second

// blobRetries are the pauses before an upload is tried again after a network failure or a stall: about ten minutes
// in all, so a coordinator restart (connection refused for a while) or a flaky link does not use them up.
var blobRetries = func() []time.Duration {
	d := []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second}
	for len(d) < 22 {
		d = append(d, 30*time.Second)
	}
	return d
}()

// stallGuard cancels a transfer that has made no progress for BlobStall.
type stallGuard struct {
	mu   sync.Mutex
	last time.Time
	done chan struct{}
	once sync.Once
}

func newStallGuard(cancel context.CancelFunc) *stallGuard {
	g := &stallGuard{last: time.Now(), done: make(chan struct{})}
	limit := BlobStall
	go func() {
		t := time.NewTicker(limit / 6)
		defer t.Stop()
		for {
			select {
			case <-g.done:
				return
			case <-t.C:
				g.mu.Lock()
				stalled := time.Since(g.last) > limit
				g.mu.Unlock()
				if stalled {
					cancel()
					return
				}
			}
		}
	}()
	return g
}

func (g *stallGuard) progress() {
	g.mu.Lock()
	g.last = time.Now()
	g.mu.Unlock()
}

func (g *stallGuard) stop() { g.once.Do(func() { close(g.done) }) }

// guardedReader notes progress on every read.
type guardedReader struct {
	r io.Reader
	g *stallGuard
}

func (r guardedReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.g.progress()
	}
	return n, err
}

// guardedBody is a response body under a stall guard; closing it ends the guard.
type guardedBody struct {
	guardedReader
	c      io.Closer
	cancel context.CancelFunc
}

func (b guardedBody) Close() error {
	b.g.stop()
	err := b.c.Close()
	b.cancel()
	return err
}

// heldLeases is what a call carries to renew the caller's leases.
func (c Client) heldLeases() []string {
	if c.Leases != nil {
		return c.Leases()
	}
	var out []string
	for _, id := range strings.Split(os.Getenv("DALEQ_LEASE"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// ErrUnavailable means the daemon could not be reached (and could not be started).
var ErrUnavailable = errors.New("daleq daemon unavailable")

// coordinatorDown is ErrUnavailable on a node: the coordinator, not a local daemon, could not be reached.
type coordinatorDown struct {
	addr string
	err  error
}

func (e coordinatorDown) Error() string {
	return fmt.Sprintf("the coordinator at %s is unreachable (%v); jobs running here keep running", e.addr, e.err)
}
func (e coordinatorDown) Unwrap() []error { return []error{ErrUnavailable, e.err} }

// Call sends one request and returns the response. A response with ok=false becomes an error.
func (c Client) Call(req server.Request) (server.Response, error) {
	if req.Op == server.OpSubmit && req.Job != nil {
		if err := checkClaudeDeny(*req.Job); err != nil {
			return server.Response{}, err
		}
	}
	req.Schema = model.SchemaVersion
	if req.Op != server.OpRenew && req.Op != server.OpSync {
		req.Leases = append(req.Leases, c.heldLeases()...)
	}
	if req.Job != nil && req.Job.Path == "" {
		j := *req.Job
		j.Path = os.Getenv("PATH") // jobs run with the submitter's tools, not the daemon starter's
		req.Job = &j
	}
	if c.Remote != nil && c.AutoStart && req.Op != server.OpSync {
		c.ensureLocal() // this machine's node runs in the local daemon
	}
	if c.Remote != nil && req.Op == server.OpSubmit && req.Job != nil && !req.Job.Prepared {
		// The coordinator is another machine: what needs this machine's files happens here.
		j, err := prepareHere(c.Paths, *req.Job)
		if err != nil {
			return server.Response{}, &Error{Code: "bad_request", Msg: err.Error()}
		}
		req.Job = &j
	}
	if c.Cluster && req.Op == server.OpSubmit && req.Job != nil && req.Job.Snapshot == nil && !req.Job.Here && req.Job.Cwd != "" {
		err := c.attachSnapshot(req.Job)
		if err != nil && isUnreachable(err) && c.reroute() {
			err = c.attachSnapshot(req.Job)
		}
		if err != nil {
			return server.Response{}, err
		}
	}
	res, err := c.send(req)
	if err != nil && isUnreachable(err) && c.reroute() {
		res, err = c.send(req)
	}
	if err != nil && c.AutoStart && isUnreachable(err) && c.Remote == nil {
		if serr := c.startDaemon(); serr != nil {
			return res, fmt.Errorf("%w: %v (start failed: %v)", ErrUnavailable, c.Paths.ExplainSocketError(err), serr)
		}
		res, err = c.send(req)
	}
	if err != nil {
		if isUnreachable(err) {
			if c.Remote != nil {
				return res, coordinatorDown{c.Remote.Addr(), err}
			}
			return res, fmt.Errorf("%w: %v", ErrUnavailable, c.Paths.ExplainSocketError(err))
		}
		return res, err
	}
	if !res.OK && res.Code == "moved" && c.Remote != nil && res.Error != "" && res.Error != c.Remote.Addr() {
		// The coordinator role moved: follow it, and remember it for the next call.
		c.Remote.SetAddr(res.Error)
		if cfg, err := cluster.Load(c.Paths); err == nil && cfg.Role == cluster.Node {
			cfg.Coordinator = res.Error
			_ = cluster.Save(c.Paths, cfg)
		}
		if res, err = c.send(req); err != nil {
			return res, err
		}
	}
	if !res.OK {
		return res, &Error{Code: res.Code, Msg: res.Error}
	}
	return res, nil
}

// Error is an error the daemon answered with.
type Error struct {
	Code string // not_found, bad_request, denied (a Claude Code deny rule), internal
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// ErrorCode is the daemon's code for the error (the node agent checks for "removed" without importing this package).
func (e *Error) ErrorCode() string { return e.Code }

// IsUsage reports whether err is the caller's mistake (unknown job, invalid request) rather than daleq's.
func IsUsage(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Code == "not_found" || e.Code == "bad_request" || e.Code == "denied")
}

// checkClaudeDeny refuses a job whose command, notify command or ready_cmd matches one of Claude Code's Bash deny rules.
// A command handed to daleq never passes Claude Code's own Bash check, so this is where the user's rules hold.
// It runs where the job is submitted (the agent's machine), with the settings of the job's directory and of the
// submitter's (Claude Code starts the MCP server in its project).
// jobShells is the shell, or the shells, that may run a job's command, for the deny check: the one it names, else
// the default of the OS or shell family it is pinned to, else any (it may land on a node of either kind).
func jobShells(j model.Request) []string {
	switch j.Shell {
	case "sh", "bash":
		return []string{claudeperm.Sh}
	case "cmd":
		return []string{claudeperm.Cmd}
	case "powershell", "pwsh":
		return []string{claudeperm.PowerShell}
	}
	switch {
	case j.OS == "windows" || j.ShellFamily == "cmd":
		return []string{claudeperm.Cmd}
	case j.OS != "" || j.ShellFamily == "sh":
		return []string{claudeperm.Sh}
	}
	return claudeperm.AnyShell
}

func checkClaudeDeny(j model.Request) error {
	wd, _ := os.Getwd()
	rules, err := claudeperm.Load(j.Cwd, wd)
	if err != nil {
		return &Error{Code: "denied", Msg: fmt.Sprintf("refused: cannot read Claude Code's permission rules (%v); "+
			"fix the file so its Bash deny rules can be checked", err)}
	}
	for _, c := range []struct {
		what, cmd string
		shells    []string
	}{{"command", j.Cmd, jobShells(j)}, {"notify command", j.Notify, claudeperm.AnyShell},
		{"ready_cmd", j.ReadyCmd, jobShells(j)}} { // the ready probe's command runs under the job's shell
		if r, denied := claudeperm.DeniedIn(rules, c.cmd, c.shells...); denied {
			return &Error{Code: "denied", Msg: fmt.Sprintf("refused: the job's %s matches the Claude Code permission rule "+
				"deny %s (in %s). daleq honours Bash deny rules; this command is not to be run. Ask the user.",
				c.what, r.Text(), r.Source)}
		}
	}
	return nil
}

// reroute points a node's client at another address of its coordinator, when the saved one cannot be reached: a
// name that stopped resolving, an address the router gave to something else. The node's daemon may still be
// talking to the coordinator over a connection it opened earlier, so the saved address being dead says little. The
// client looks where the daemon looks: the address the node joined with, the other members' addresses, and then
// whoever answers for this cluster on the local network. An address counts only when it answers over TLS with a
// certificate of the cluster's CA. Each is tried once per process. It reports whether the client now points at an
// address that answered.
func (c Client) reroute() bool {
	r := c.Remote
	if r == nil {
		return false
	}
	cfg, err := cluster.Load(c.Paths)
	if err != nil || cfg.Role != cluster.Node {
		return false
	}
	try := func(addrs []string) bool {
		for _, a := range addrs {
			if a == "" || !r.firstTry(a) {
				continue
			}
			probe := Client{Paths: c.Paths, Remote: NewRemote(a, r.TLS)}
			if _, err := probe.sendHTTPS(server.Request{Schema: model.SchemaVersion, Op: server.OpPing}); err == nil {
				r.SetAddr(a)
				return true
			}
		}
		return false
	}
	r.firstTry(r.Addr())
	if try(append([]string{cfg.Joined}, cluster.LoadPeers(c.Paths)...)) {
		return true
	}
	var local server.Config
	if _ = store.ReadJSON(c.Paths.Config(), &local); local.Discovery == "off" || !r.firstTry("(local network)") {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return try(cluster.Discover(ctx, cfg.CAFingerprint, cluster.Port(cfg.Coordinator), 2*time.Second))
}

// firstTry notes that addr is being tried and says whether that is the first time.
func (r *Remote) firstTry(addr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tried == nil {
		r.tried = map[string]bool{}
	}
	if r.tried[addr] {
		return false
	}
	r.tried[addr] = true
	return true
}

func isUnreachable(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func (c Client) send(req server.Request) (server.Response, error) {
	if c.Remote != nil {
		return c.sendHTTPS(req)
	}
	return c.sendUnix(req)
}

func (c Client) sendHTTPS(req server.Request) (server.Response, error) {
	var res server.Response
	r := c.Remote
	body, _ := json.Marshal(req)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second+time.Duration(req.MaxWaitSec*float64(time.Second)))
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+r.Addr()+"/v1/rpc", bytes.NewReader(body))
	if err != nil {
		return res, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hres, err := r.http.Do(hreq)
	if err != nil {
		return res, err
	}
	defer hres.Body.Close()
	if err := json.NewDecoder(io.LimitReader(hres.Body, 256<<20)).Decode(&res); err != nil {
		return res, fmt.Errorf("bad response from coordinator (%s): %w", hres.Status, err)
	}
	return res, nil
}

// ensureLocal starts the local daemon (this machine's node) if it is not running.
func (c Client) ensureLocal() {
	if _, err := c.sendUnix(server.Request{Schema: model.SchemaVersion, Op: server.OpPing}); err != nil && isUnreachable(err) {
		_ = c.startDaemon()
	}
}

func (c Client) sendUnix(req server.Request) (server.Response, error) {
	var res server.Response
	if err := c.Paths.CheckSocket(); err != nil {
		return res, err
	}
	conn, err := net.DialTimeout("unix", c.Paths.Socket(), 3*time.Second)
	if err != nil {
		return res, err
	}
	defer conn.Close()
	timeout := 30*time.Second + time.Duration(req.MaxWaitSec*float64(time.Second))
	_ = conn.SetDeadline(time.Now().Add(timeout))
	data, _ := json.Marshal(req)
	if _, err := conn.Write(append(data, '\n')); err != nil {
		return res, err
	}
	line, err := bufio.NewReaderSize(conn, 1<<20).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return res, fmt.Errorf("read response: %w", err)
	}
	if err := json.Unmarshal(line, &res); err != nil {
		return res, fmt.Errorf("bad response: %w", err)
	}
	return res, nil
}

// startService starts the per-user service when it serves the daleq home root, and says whether it did. On
// macOS a daemon spawned here would be the calling app's for Local Network access (the terminal, the Claude Code
// session running this command) and lose the local network once that process ends; started by launchd, it is
// its own. Tests replace it.
var startService = func(root string) bool {
	m := service.Default()
	return m.ServesHome(root) && m.Kickstart() == nil
}

// startDaemon starts the daemon, through the service when one serves this home, else as `daleq serve` detached,
// and waits for it to answer.
func (c Client) startDaemon() error {
	if startService(c.Paths.Root) && c.awaitDaemon(5*time.Second) {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := c.Paths.Ensure(); err != nil {
		return err
	}
	logf, err := os.OpenFile(c.Paths.DaemonLog(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "serve") // detached below: no console, so no window
	cmd.Env = append(os.Environ(), "DALEQ_HOME="+c.Paths.Root)
	cmd.Stdout, cmd.Stderr = logf, logf
	proc.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait() //nolint:errcheck // reap it if it exits while we are still here
	if c.awaitDaemon(5 * time.Second) {
		return nil
	}
	return fmt.Errorf("daemon did not come up; see %s", c.Paths.DaemonLog())
}

// awaitDaemon waits up to wait for the local daemon to answer.
func (c Client) awaitDaemon(wait time.Duration) bool {
	for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if _, err := c.sendUnix(server.Request{Schema: model.SchemaVersion, Op: server.OpPing}); err == nil {
			return true
		}
	}
	return false
}

// ReconnectFor is how long a wait keeps trying to reach the daemon after losing it (a restart for an update, a
// coordinator moving): the job runs on under its supervisor meanwhile.
var ReconnectFor = 30 * time.Second

// callRetrying is Call for requests that are safe to repeat: a lost connection (the daemon restarting mid-call) is
// retried for ReconnectFor; an answer from the daemon, error or not, is returned as is.
func (c Client) callRetrying(req server.Request) (server.Response, error) {
	give := time.Now().Add(ReconnectFor)
	for pause := 200 * time.Millisecond; ; pause = min(pause*2, 3*time.Second) {
		res, err := c.Call(req)
		var answered *Error
		if err == nil || errors.As(err, &answered) || !time.Now().Before(give) {
			if err != nil && answered == nil {
				err = fmt.Errorf("%w (lost the daemon for %s while waiting; the job may still be running: daleq wait %s)", err, ReconnectFor, req.Ref)
			}
			return res, err
		}
		time.Sleep(pause)
	}
}

// WaitFor waits up to maxWait in total (0 = no limit), in server-bounded chunks, and returns the last view.
func (c Client) WaitFor(ref string, maxWait time.Duration, untilReady bool, progress func(model.View)) (model.View, error) {
	var deadline time.Time
	if maxWait > 0 {
		deadline = time.Now().Add(maxWait)
	}
	for {
		chunk := server.MaxWait
		if !deadline.IsZero() {
			left := time.Until(deadline)
			if left <= 0 {
				left = time.Millisecond
			}
			if left < chunk {
				chunk = left
			}
		}
		res, err := c.callRetrying(server.Request{Op: server.OpWait, Ref: ref, MaxWaitSec: chunk.Seconds(), UntilReady: untilReady})
		if err != nil {
			return model.View{}, err
		}
		v := *res.Job
		if v.State.Terminal() || (untilReady && v.State == model.Ready) {
			return v, nil
		}
		if progress != nil {
			progress(v)
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return v, nil
		}
		ref = v.ID
	}
}

// Coordinator syncs a node with the daemon over the socket (server.Coordinator).
type Coordinator struct{ Client Client }

// Blob opens a blob of the coordinator's store.
func (c Coordinator) Blob(sha string) (io.ReadCloser, error) { return c.Client.Blob(sha) }

// PutBlob hands the coordinator a blob of the node's store.
func (c Coordinator) PutBlob(store blob.Store, sha string) error {
	if c.Client.Remote != nil {
		return c.Client.Remote.putBlob(store, sha, true)
	}
	return server.CopyBlob(store, blob.In(c.Client.Paths.Root), sha)
}

func (c Coordinator) Sync(r server.SyncRequest) (server.SyncResponse, error) {
	res, err := c.Client.Call(server.Request{Op: server.OpSync, Sync: &r})
	if err != nil {
		return server.SyncResponse{}, err
	}
	if res.Sync == nil {
		return server.SyncResponse{}, errors.New("node_sync: empty answer")
	}
	return *res.Sync, nil
}

// attachSnapshot snapshots the job's source so it can run on another machine. Outside git there is nothing to
// snapshot: the job then runs where it was submitted.
func (c Client) attachSnapshot(j *model.Request) error {
	local := blob.In(c.Paths.Root)
	snap, err := snapshot.Take(j.Cwd, local)
	if errors.Is(err, snapshot.ErrNotGit) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("snapshot of %s: %w (submit with --here to run it on this machine only)", j.Cwd, err)
	}
	if c.Remote != nil {
		for _, sha := range snap.Blobs() {
			if err := c.Remote.putBlob(local, sha, false); err != nil {
				if isUnreachable(err) {
					return coordinatorDown{c.Remote.Addr(), err}
				}
				return fmt.Errorf("upload snapshot: %w", err)
			}
		}
	}
	j.Snapshot = snap
	if j.Prepared {
		j.SourceFingerprint = snapshot.Fingerprint(snap)
	}
	return nil
}

// putBlob uploads a blob to the coordinator unless it has it already.
// A node's output upload is retried (a transient failure must not turn a finished build into a failure); a
// submit's snapshot upload fails at once, so the person submitting hears about it.
func (r *Remote) putBlob(store blob.Store, sha string, retry bool) error {
	var err error
	for attempt := 0; ; attempt++ {
		var again bool
		if again, err = r.putBlobOnce(store, sha); err == nil || !again || !retry || attempt >= len(blobRetries) {
			if err != nil && attempt > 0 {
				err = fmt.Errorf("%w (after %d tries)", err, attempt+1)
			}
			return err
		}
		time.Sleep(blobRetries[attempt])
	}
}

// putBlobOnce uploads a blob once and says whether a failure is worth retrying (network trouble, a stall, a
// coordinator error), as opposed to a refusal.
func (r *Remote) putBlobOnce(store blob.Store, sha string) (retry bool, err error) {
	url := "https://" + r.Addr() + "/v1/blobs/" + sha
	hctx, hcancel := context.WithTimeout(context.Background(), 30*time.Second)
	head, err := http.NewRequestWithContext(hctx, http.MethodHead, url, nil)
	if err != nil {
		hcancel()
		return false, err
	}
	if res, err := r.bulk.Do(head); err == nil {
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			hcancel()
			return false, nil
		}
	}
	hcancel()
	f, err := store.Open(sha)
	if err != nil {
		return false, err
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := newStallGuard(cancel)
	defer g.stop()
	put, err := http.NewRequestWithContext(ctx, http.MethodPut, url, guardedReader{r: f, g: g})
	if err != nil {
		return false, err
	}
	if fi, err := f.Stat(); err == nil {
		put.ContentLength = fi.Size()
	}
	res, err := r.bulk.Do(put)
	if err != nil {
		if ctx.Err() != nil {
			return true, fmt.Errorf("upload of blob %s made no progress for %s", sha[:10], BlobStall)
		}
		return true, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 1024))
		return res.StatusCode >= 500, fmt.Errorf("coordinator refused blob %s: %s %s", sha[:10], res.Status, strings.TrimSpace(string(msg)))
	}
	return false, nil
}

// Blob opens a blob of the coordinator's store: over HTTPS, or straight from a home it shares.
func (c Client) Blob(sha string) (io.ReadCloser, error) {
	if c.Remote == nil {
		return blob.In(c.Paths.Root).Open(sha)
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := newStallGuard(cancel)
	fail := func(err error) (io.ReadCloser, error) {
		g.stop()
		cancel()
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+c.Remote.Addr()+"/v1/blobs/"+sha, nil)
	if err != nil {
		return fail(err)
	}
	res, err := c.Remote.bulk.Do(req)
	if err != nil {
		if isUnreachable(err) && c.reroute() {
			g.stop()
			cancel()
			return c.Blob(sha)
		}
		return fail(err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return fail(fmt.Errorf("blob %s: %s", sha[:10], res.Status))
	}
	return guardedBody{guardedReader: guardedReader{r: res.Body, g: g}, c: res.Body, cancel: cancel}, nil
}

// prepareHere checks the cwd, runs a plugin job's Prepare and takes the source fingerprint on the submitting
// machine.
func prepareHere(paths store.Paths, j model.Request) (model.Request, error) {
	if j.Cwd == "" {
		return j, errors.New("cwd is required")
	}
	if fi, err := os.Stat(j.Cwd); err != nil || !fi.IsDir() {
		return j, fmt.Errorf("cwd is not a directory: %s", j.Cwd)
	}
	if j.Plugin != "" {
		var err error
		var cfg server.Config // this machine's plugin settings
		_ = store.ReadJSON(paths.Config(), &cfg)
		if j, err = server.PreparePlugin(j, cfg.Plugins[j.Plugin]); err != nil {
			return j, err
		}
	}
	j.SourceFingerprint, j.ReuseFallback = fingerprint.Scoped(j.Cwd, j.Cmd, j.Outputs, j.ReuseOn)
	j.Prepared = true
	return j, nil
}

// Fetched is an output Fetch unpacked.
type Fetched struct {
	Name  string `json:"name"`
	Dest  string `json:"dest"`
	Files int    `json:"files"`
}

// Fetch unpacks a finished job's kept outputs (all, or the one named) into dest.
func (c Client) Fetch(ref, name, dest string) ([]Fetched, error) {
	res, err := c.Call(server.Request{Op: server.OpStatus, Ref: ref})
	if err != nil {
		return nil, err
	}
	v := res.Job
	if len(v.Outputs) == 0 {
		return nil, fmt.Errorf("job %s kept no outputs (%s; declare them with --output)", v.ID, v.State)
	}
	names := make([]string, 0, len(v.Outputs))
	for n := range v.Outputs {
		if name == "" || n == name {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("job %s has no output %q", v.ID, name)
	}
	sort.Strings(names)
	var out []Fetched
	for _, n := range names {
		rc, err := c.Blob(v.Outputs[n].Blob)
		if err != nil {
			return out, fmt.Errorf("output %s: %w", n, err)
		}
		files, err := pack.Unpack(rc, dest)
		rc.Close()
		if err != nil {
			return out, fmt.Errorf("output %s: %w", n, err)
		}
		out = append(out, Fetched{Name: n, Dest: dest, Files: files})
	}
	return out, nil
}
