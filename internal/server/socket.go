package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// Version of daleq, reported by ping.
const Version = "1.2.0"

// Op names a protocol operation.
type Op string

const (
	OpPing   Op = "ping"
	OpSubmit Op = "submit"
	OpStatus Op = "status"
	OpList   Op = "list"
	OpWait   Op = "wait"
	OpLogs   Op = "logs"
	OpCancel Op = "cancel"
	OpKeep   Op = "keep" // a job with check-ins is still needed: answer the open question, reset the clock
	OpPrune  Op = "prune"
	OpPools  Op = "pools"
	OpReset  Op = "pool_reset"   // Ref = POOL/N or POOL/ID: heal the slot again (after fixing a broken one)
	OpSync   Op = "node_sync"    // a node reports on its jobs and gets its orders (Sync)
	OpNodes  Op = "nodes"        // the nodes that have synced
	OpUpdate Op = "update_nodes" // Update: offer the nodes it names a release; without a tag: withdraw the offer
	OpMove   Op = "move_coordinator"

	// Agent-held pool leases. Any request may also carry lease ids in Leases, which renews them.
	OpLease   Op = "lease"         // LeaseRequest: lease a free slot (waiting up to MaxWaitSec)
	OpRenew   Op = "lease_renew"   // Leases: renew these, or say why they are gone
	OpRelease Op = "lease_release" // Ref = lease id: end it; the slot heals before reuse
	OpLeases  Op = "leases"        // live leases and the recently ended ones
)

// Request is one JSON line from a client; one request per connection.
type Request struct {
	Schema     int            `json:"schema"`
	Op         Op             `json:"op"`
	Job        *model.Request `json:"job,omitempty"`
	Ref        string         `json:"ref,omitempty"` // job id, key, or unique id prefix/suffix
	MaxWaitSec float64        `json:"max_wait_sec,omitempty"`
	UntilReady bool           `json:"until_ready,omitempty"`
	Offset     int64          `json:"offset,omitempty"`
	MaxBytes   int64          `json:"max_bytes,omitempty"`
	TailLines  int            `json:"tail_lines,omitempty"`
	Grep       string         `json:"grep,omitempty"` // logs: only the lines matching this regexp (RE2)
	Since      string         `json:"since,omitempty"`
	Until      string         `json:"until,omitempty"`
	CtxBefore  int            `json:"context_before,omitempty"`
	CtxAfter   int            `json:"context_after,omitempty"`
	Limit      int            `json:"limit,omitempty"`
	All        bool           `json:"all,omitempty"`
	Sync       *SyncRequest   `json:"sync,omitempty"`
	LeaseReq   *LeaseRequest  `json:"lease_request,omitempty"`
	Leases     []string       `json:"leases,omitempty"` // lease ids the caller holds: renewed by this call
	Move       *MoveRequest   `json:"move,omitempty"`
	Update     *UpdateOffer   `json:"update,omitempty"`
}

// Response is the JSON line the daemon answers with.
type Response struct {
	Schema  int             `json:"schema"`
	OK      bool            `json:"ok"`
	Error   string          `json:"error,omitempty"`
	Code    string          `json:"code,omitempty"` // with Error: not_found, bad_request or internal
	Job     *model.View     `json:"job,omitempty"`
	Jobs    []model.View    `json:"jobs,omitempty"`
	Total   int             `json:"total,omitempty"` // list: every job the daemon keeps, of which Jobs may be a part
	Logs    *LogChunk       `json:"logs,omitempty"`
	Grep    *GrepChunk      `json:"grep,omitempty"`
	Pruned  []string        `json:"pruned,omitempty"`
	Pools   map[string]Pool `json:"pools,omitempty"`
	Version string          `json:"version,omitempty"`
	Build   string          `json:"build,omitempty"` // ping: Build() of the daemon binary
	Pid     int             `json:"pid,omitempty"`   // ping: the daemon's process id (daleq stop)
	// EnvNames (ping with All) are the names, never the values, of the daemon's environment variables, which
	// jobs inherit: a client can tell which of its own a job would not get.
	EnvNames []string      `json:"env_names,omitempty"`
	Sync     *SyncResponse `json:"sync,omitempty"`
	Nodes    []NodeView    `json:"nodes,omitempty"`
	Lease    *Lease        `json:"lease,omitempty"`
	Leases   []Lease       `json:"leases,omitempty"`
	// Awake (ping): whether this daemon keeps its machine from sleeping.
	Awake *model.AwakeStatus `json:"awake,omitempty"`
}

// Handle answers one request.
func (d *Daemon) Handle(req Request) Response {
	res := Response{Schema: model.SchemaVersion, OK: true}
	fail := func(err error) Response {
		code := "internal"
		switch {
		case errors.Is(err, ErrNotFound):
			code = "not_found"
		case errors.Is(err, ErrBadRequest):
			code = "bad_request"
		case errors.Is(err, ErrBusy):
			code = "busy"
		}
		return Response{Schema: model.SchemaVersion, Error: err.Error(), Code: code}
	}
	if req.Schema > model.SchemaVersion {
		return fail(fmt.Errorf("%w: request schema %d is newer than this daemon's %d; restart the daemon after updating", ErrBadRequest, req.Schema, model.SchemaVersion))
	}
	if req.Op != OpRenew {
		d.touchLeases(req.Leases)
	}
	view := func(v model.View, err error) Response {
		if err != nil {
			return fail(err)
		}
		res.Job = &v
		return res
	}
	switch req.Op {
	case OpPing:
		res.Version = Version
		res.Build = Build()
		res.Pid = os.Getpid()
		st := d.AwakeStatus()
		res.Awake = &st
		if req.All {
			for _, kv := range os.Environ() {
				if k, _, ok := strings.Cut(kv, "="); ok {
					res.EnvNames = append(res.EnvNames, k)
				}
			}
		}
		return res
	case OpSubmit:
		if req.Job == nil {
			return fail(fmt.Errorf("%w: submit needs a job", ErrBadRequest))
		}
		return view(d.Submit(*req.Job))
	case OpStatus:
		return view(d.Status(req.Ref))
	case OpWait:
		return view(d.Wait(req.Ref, time.Duration(req.MaxWaitSec*float64(time.Second)), req.UntilReady))
	case OpCancel:
		return view(d.Cancel(req.Ref))
	case OpKeep:
		return view(d.Keep(req.Ref))
	case OpList:
		limit := req.Limit
		if limit <= 0 {
			limit = 10
		}
		res.Jobs = d.List(limit, req.All)
		res.Total = d.Count()
		return res
	case OpLogs:
		opt := LogOptions{Since: req.Since, Until: req.Until, Before: req.CtxBefore, After: req.CtxAfter}
		if req.Grep != "" {
			g, err := d.GrepLogsIn(req.Ref, req.Grep, req.Offset, req.MaxBytes, opt)
			if err != nil {
				return fail(err)
			}
			res.Grep = &g
			return res
		}
		c, err := d.LogsIn(req.Ref, req.Offset, req.MaxBytes, req.TailLines, opt)
		if err != nil {
			return fail(err)
		}
		res.Logs = &c
		return res
	case OpPrune:
		res.Pruned = d.Prune()
		return res
	case OpPools:
		res.Pools = d.Pools()
		return res
	case OpSync:
		if req.Sync == nil || req.Sync.Node.ID == "" {
			return fail(fmt.Errorf("%w: node_sync needs a node id", ErrBadRequest))
		}
		r := d.Sync(*req.Sync)
		res.Sync = &r
		return res
	case OpNodes:
		res.Nodes = d.Nodes()
		return res
	case OpUpdate:
		if d.ClusterPort == "" {
			return fail(fmt.Errorf("%w: this daemon does not coordinate a cluster", ErrBadRequest))
		}
		if err := d.SetUpdate(req.Update); err != nil {
			return fail(err)
		}
		return res
	case OpMove:
		if req.Move == nil || req.Move.Node == "" {
			return fail(fmt.Errorf("%w: move_coordinator needs a node", ErrBadRequest))
		}
		if d.ClusterPort == "" {
			return fail(fmt.Errorf("%w: this daemon does not coordinate a cluster", ErrBadRequest))
		}
		if err := d.StartMove(*req.Move, d.ClusterPort); err != nil {
			return fail(err)
		}
		res.Version = Version
		return res
	case OpLease:
		if req.LeaseReq == nil || req.LeaseReq.Pool == "" {
			return fail(fmt.Errorf("%w: lease needs a pool", ErrBadRequest))
		}
		l, err := d.AcquireLease(*req.LeaseReq, time.Duration(req.MaxWaitSec*float64(time.Second)))
		if err != nil {
			return fail(err)
		}
		res.Lease = &l
		return res
	case OpRenew:
		if len(req.Leases) == 0 {
			return fail(fmt.Errorf("%w: lease_renew needs lease ids", ErrBadRequest))
		}
		ls, err := d.RenewLeases(req.Leases)
		res.Leases = ls
		if err != nil {
			r := fail(err)
			r.Leases = ls
			return r
		}
		return res
	case OpRelease:
		l, err := d.ReleaseLease(req.Ref)
		if err != nil {
			return fail(err)
		}
		res.Lease = &l
		return res
	case OpLeases:
		res.Leases = d.Leases()
		return res
	case OpReset:
		pools, err := d.ResetSlot(req.Ref)
		if err != nil {
			return fail(err)
		}
		res.Pools = pools
		return res
	}
	return fail(fmt.Errorf("%w: unknown op %q", ErrBadRequest, req.Op))
}

// AdoptLock hands the daemon the daemon lock its caller already holds (taken before New, so that a standby
// instance loads the jobs only once it is the daemon).
func (d *Daemon) AdoptLock(release func()) { d.releaseLock = release }

// Serve listens on the unix socket at path until the listener fails. The daemon lock in daleq's home makes it
// the only daemon there for as long as it lives (several agents may start one at the same moment); a stale
// socket file is then safe to replace.
func (d *Daemon) Serve(path string) (net.Listener, error) {
	if d.releaseLock == nil {
		release, err := proc.HoldLock(d.Paths.DaemonLock())
		if errors.Is(err, proc.ErrLocked) {
			return nil, fmt.Errorf("another daleq daemon is running for %s", d.Paths.Root)
		}
		if err != nil {
			return nil, fmt.Errorf("daemon lock: %w", err)
		}
		d.releaseLock = release
	}
	if _, err := os.Stat(path); err == nil {
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, fmt.Errorf("another daleq daemon is listening on %s", path)
		}
		os.Remove(path)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go d.serveConn(c)
		}
	}()
	if err := checkReachable(l, path); err != nil {
		return nil, err
	}
	return l, nil
}

// checkReachable connects to the socket just bound. On Windows, bind can succeed where connect then fails (a
// folder a packaged app virtualizes); a daemon that nobody can reach must say so and exit, not log "serving".
func checkReachable(l net.Listener, path string) error {
	c, err := net.DialTimeout("unix", path, 3*time.Second)
	if err != nil {
		l.Close()
		os.Remove(path)
		return fmt.Errorf("listening on %s, but connecting to it fails: %w", path, err)
	}
	c.Close()
	return nil
}

func (d *Daemon) serveConn(c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReaderSize(c, 1<<20).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req Request
	var res Response
	if err := json.Unmarshal(line, &req); err != nil {
		res = Response{Schema: model.SchemaVersion, Error: "bad request: " + err.Error()}
	} else {
		res = d.Handle(req)
	}
	out, _ := json.Marshal(res)
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, _ = c.Write(append(out, '\n'))
}
