package server

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// ServeNodeSocket is the unix socket of a machine that only runs a node (its coordinator is elsewhere). It answers
// pings, so clients there can tell the node is up; every other call goes to the coordinator over HTTPS.
func ServeNodeSocket(path, coordinator string) (net.Listener, error) {
	if _, err := os.Stat(path); err == nil {
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, ErrAlreadyServing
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
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				line, _ := bufio.NewReaderSize(c, 1<<20).ReadBytes('\n')
				var req Request
				res := Response{Schema: model.SchemaVersion}
				if json.Unmarshal(line, &req) == nil && req.Op == OpPing {
					res.OK, res.Version, res.Pid = true, Version, os.Getpid()
				} else {
					res.Error, res.Code = "this machine is a node; its coordinator is "+coordinator, "bad_request"
				}
				out, _ := json.Marshal(res)
				_, _ = c.Write(append(out, '\n'))
			}(c)
		}
	}()
	if err := checkReachable(l, path); err != nil {
		return nil, err
	}
	return l, nil
}

// ErrAlreadyServing means another daemon answers on the socket.
var ErrAlreadyServing = errAlreadyServing{}

type errAlreadyServing struct{}

func (errAlreadyServing) Error() string { return "another daleq daemon is listening on the socket" }
