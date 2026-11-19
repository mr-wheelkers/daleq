//go:build !windows

package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/watch"
)

// The watcher and ready probes against a real daemon: a server that says nothing and becomes ready by a probe is
// reported with the check that passed, as a ready_on server is with its own; and a probe's ready state that
// `wait --until-ready` returned is marked handed and not reported.
func TestWatchReportsAProbeReadyWithItsCheck(t *testing.T) {
	root, err := os.MkdirTemp("", "dw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	t.Setenv("DALEQ_LEASE", "")
	p := store.Paths{Root: root}
	cl := client.Client{Paths: p}
	d, stopDaemon := watchTestDaemon(t, p)
	defer stopDaemon()

	port, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	go func() {
		for {
			c, err := port.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	submit := func(r model.Request) string {
		t.Helper()
		r.Cwd, r.Key, r.Kind, r.Session = root, "-", model.IO, "s1"
		res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &r})
		if err != nil {
			t.Fatal(err)
		}
		return res.Job.ID
	}

	var out lines
	w := &watch.Watcher{Scope: watch.ScopeFor("s1", ""), Source: watchSource{cl}, Out: &out, Started: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	// 120 ms between polls: an event is held for one poll, which is the time the wait below has to take it first.
	go func() { ran <- w.Run(ctx, 120*time.Millisecond) }()

	quiet := submit(model.Request{Cmd: "sleep 30", Label: "quiet server", ReadyTCP: port.Addr().String()})
	out.about(t, quiet, "(quiet server) ready: ready_tcp connected, still running.")
	byCmd := submit(model.Request{Cmd: "sleep 30", Label: "checked by a command", ReadyCmd: "true"})
	out.about(t, byCmd, "(checked by a command) ready: ready_cmd exited 0, still running.")
	// Two checks: the regexp can never match here, so the probe is the one that made it ready.
	both := submit(model.Request{Cmd: "sleep 30", Label: "two checks", ReadyOn: "never printed", ReadyTCP: port.Addr().String()})
	out.about(t, both, "(two checks) ready: ready_tcp connected, still running.")

	waited := submit(model.Request{Cmd: "sleep 30", Label: "waited for", ReadyTCP: port.Addr().String()})
	v, err := cl.WaitFor(waited, 10*time.Second, true, nil)
	if err != nil || v.State != model.Ready || v.ReadyBy != model.ByReadyTCP {
		t.Fatalf("wait --until-ready on a probe job: %v, state %s, ready_by %q", err, v.State, v.ReadyBy)
	}
	if res, err := cl.Call(server.Request{Op: server.OpStatus, Ref: waited}); err != nil || res.Job.Handed != model.Ready {
		t.Fatalf("a probe's ready state a wait returned is not marked handed: %v %+v", err, res.Job)
	}

	for _, id := range []string{quiet, byCmd, both, waited} {
		if _, err := d.Cancel(id); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{quiet, byCmd, both, waited} {
		out.about(t, id, "cancelled")
	}
	time.Sleep(500 * time.Millisecond) // a few more polls: nothing late, nothing twice
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	got := out.all()
	if len(got) != 7 {
		t.Fatalf("%d lines, want 7 (three ready, four cancelled):\n%s", len(got), strings.Join(got, "\n"))
	}
	for _, line := range got {
		if strings.Contains(line, waited) && strings.Contains(line, " ready: ") {
			t.Errorf("reported a ready state its waiter already had: %s", line)
		}
	}
}
