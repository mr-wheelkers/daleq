package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/pool"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// Version of taskd, reported by ping.
const Version = "0.1.0"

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
	OpPrune  Op = "prune"
	OpPools  Op = "pools"      // every pool slot
	OpReset  Op = "pool_reset" // Ref = POOL/SLOT: back to healing (after fixing a broken slot)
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
	Limit      int            `json:"limit,omitempty"`
	All        bool           `json:"all,omitempty"`
}

// Response is the JSON line the daemon answers with.
type Response struct {
	Schema  int          `json:"schema"`
	OK      bool         `json:"ok"`
	Error   string       `json:"error,omitempty"`
	Code    string       `json:"code,omitempty"` // with Error: not_found, bad_request or internal
	Job     *model.View  `json:"job,omitempty"`
	Jobs    []model.View `json:"jobs,omitempty"`
	Logs    *LogChunk    `json:"logs,omitempty"`
	Pruned  []string     `json:"pruned,omitempty"`
	Version string       `json:"version,omitempty"`
	Slots   []pool.Slot  `json:"slots,omitempty"`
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
		}
		return Response{Schema: model.SchemaVersion, Error: err.Error(), Code: code}
	}
	if req.Schema > model.SchemaVersion {
		return fail(fmt.Errorf("%w: request schema %d is newer than this daemon's %d; restart the daemon after updating", ErrBadRequest, req.Schema, model.SchemaVersion))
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
	case OpList:
		limit := req.Limit
		if limit <= 0 {
			limit = 10
		}
		res.Jobs = d.List(limit, req.All)
		return res
	case OpLogs:
		c, err := d.Logs(req.Ref, req.Offset, req.MaxBytes, req.TailLines)
		if err != nil {
			return fail(err)
		}
		res.Logs = &c
		return res
	case OpPrune:
		res.Pruned = d.Prune()
		return res
	case OpPools:
		res.Slots = d.Pools()
		return res
	case OpReset:
		slots, err := d.ResetSlot(req.Ref)
		if err != nil {
			return fail(err)
		}
		res.Slots = slots
		return res
	}
	return fail(fmt.Errorf("%w: unknown op %q", ErrBadRequest, req.Op))
}

// AdoptLock hands the daemon the daemon lock its caller already holds (taken before New, so that a standby
// instance loads the jobs only once it is the daemon).
func (d *Daemon) AdoptLock(release func()) { d.releaseLock = release }

// Serve listens on the unix socket at path until the listener fails. The daemon lock in taskd's home makes it
// the only daemon there for as long as it lives (several agents may start one at the same moment); a stale
// socket file is then safe to replace.
func (d *Daemon) Serve(path string) (net.Listener, error) {
	if d.releaseLock == nil {
		release, err := proc.HoldLock(d.Paths.DaemonLock())
		if errors.Is(err, proc.ErrLocked) {
			return nil, fmt.Errorf("another taskd daemon is running for %s", d.Paths.Root)
		}
		if err != nil {
			return nil, fmt.Errorf("daemon lock: %w", err)
		}
		d.releaseLock = release
	}
	if _, err := os.Stat(path); err == nil {
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, fmt.Errorf("another taskd daemon is listening on %s", path)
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
	return l, nil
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
