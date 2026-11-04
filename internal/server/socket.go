package server

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/mr-wheelkers/claude-the-dispatcher/internal/model"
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
	Job     *model.View  `json:"job,omitempty"`
	Jobs    []model.View `json:"jobs,omitempty"`
	Logs    *LogChunk    `json:"logs,omitempty"`
	Pruned  []string     `json:"pruned,omitempty"`
	Version string       `json:"version,omitempty"`
}

// Handle answers one request.
func (d *Daemon) Handle(req Request) Response {
	res := Response{Schema: model.SchemaVersion, OK: true}
	fail := func(err error) Response { return Response{Schema: model.SchemaVersion, Error: err.Error()} }
	if req.Schema > model.SchemaVersion {
		return fail(fmt.Errorf("request schema %d is newer than this daemon's %d; restart the daemon after updating", req.Schema, model.SchemaVersion))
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
			return fail(errors.New("submit needs a job"))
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
	}
	return fail(fmt.Errorf("unknown op %q", req.Op))
}

// Serve listens on the unix socket at path until the listener fails. A stale socket file (nobody answering) is
// replaced; a live one means another daemon runs, which is an error.
func (d *Daemon) Serve(path string) (net.Listener, error) {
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
