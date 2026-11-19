//go:build !windows

package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func hasEvent(v model.View, what string) bool {
	for _, e := range v.Events {
		if e.What == what {
			return true
		}
	}
	return false
}

func TestReadyProbesSayWhichCheckMadeTheJobReady(t *testing.T) {
	d := newDaemon(t, Config{})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	for _, c := range []struct {
		r         model.Request
		by, event string
	}{
		{model.Request{Cmd: "sleep 30", ReadyTCP: l.Addr().String()}, model.ByReadyTCP, "ready (ready_tcp connected)"},
		{model.Request{Cmd: "sleep 30", ReadyHTTP: srv.URL + "/health"}, model.ByReadyHTTP, "ready (ready_http answered)"},
		{model.Request{Cmd: "sleep 30", ReadyCmd: "true"}, model.ByReadyCmd, "ready (ready_cmd exited 0)"},
		// Either: the output matches at once, the port never opens.
		{model.Request{Cmd: "echo up; sleep 30", ReadyOn: "up", ReadyTCP: closedAddr(t)}, model.ByReadyOn, "ready (ready_on matched)"},
	} {
		c.r.Cwd, c.r.Key, c.r.Kind = t.TempDir(), "-", model.IO
		v, err := d.Submit(c.r)
		if err != nil {
			t.Fatal(err)
		}
		r, err := d.Wait(v.ID, 10*time.Second, true)
		if err != nil || r.State != model.Ready || r.ReadyAt == nil || r.ReadyBy != c.by || !hasEvent(r, c.event) {
			t.Fatalf("%s: %v %s ready_by=%q events=%v", c.by, err, r.State, r.ReadyBy, r.Events)
		}
		d.Cancel(v.ID)
		if v := waitDone(t, d, v.ID); v.State != model.Cancelled || v.ReadyBy != c.by {
			t.Fatalf("%s: finished %s ready_by=%q", c.by, v.State, v.ReadyBy)
		}
	}
}

func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// A job whose probe never passes ends when its command does: the probe holds nothing.
func TestNeverReadyProbeDoesNotKeepAFinishedJob(t *testing.T) {
	d := newDaemon(t, Config{})
	began := time.Now()
	v, err := d.Submit(model.Request{Cmd: "echo done", Cwd: t.TempDir(), Key: "-", ReadyTCP: closedAddr(t), ReadyCmd: "sleep 60"})
	if err != nil {
		t.Fatal(err)
	}
	if v := waitDone(t, d, v.ID); v.State != model.Succeeded || v.ReadyAt != nil || v.ReadyBy != "" || time.Since(began) > 8*time.Second {
		t.Fatalf("%s ready=%v after %s", v.State, v.ReadyAt, time.Since(began))
	}
}

func TestReadyProbesReachOnlyThisMachineUnlessConfigured(t *testing.T) {
	d := newDaemon(t, Config{})
	for _, r := range []model.Request{
		{Cmd: "true", ReadyHTTP: "http://example.com/health"},
		{Cmd: "true", ReadyHTTP: "http://169.254.169.254/"},
		{Cmd: "true", ReadyTCP: "10.0.0.7:22"},
		{Cmd: "true", ReadyTCP: "db.internal:5432"},
	} {
		r.Cwd, r.Key = t.TempDir(), "-"
		_, err := d.Submit(r)
		if err == nil || !strings.Contains(err.Error(), "only reach this machine") || !strings.Contains(err.Error(), "ready_hosts") {
			t.Fatalf("%+v: %v", r, err)
		}
	}
	if _, err := d.normalize(model.Request{Cmd: "true", Cwd: t.TempDir(), ReadyHTTP: "localhost:3000"}); err == nil {
		t.Fatal("a ready_http that is not a URL was accepted")
	}
	// The user's config.json is the one place that can widen it: not the job, not the repository.
	open := newDaemon(t, Config{ReadyHosts: []string{"db.internal"}})
	r, err := open.normalize(model.Request{Cmd: "true", Cwd: t.TempDir(), ReadyTCP: "db.internal:5432"})
	if err != nil || r.ReadyTCP != "db.internal:5432" {
		t.Fatalf("%v %+v", err, r)
	}
	if _, err := open.normalize(model.Request{Cmd: "true", Cwd: t.TempDir(), ReadyTCP: "other.internal:5432"}); err == nil {
		t.Fatal("a host that is not in ready_hosts was accepted")
	}
}

// A job with only a probe is a server, as with ready_on: check-ins instead of the 30-minute clock, never reused.
func TestProbeJobIsAServer(t *testing.T) {
	d := newDaemon(t, Config{})
	for _, r := range []model.Request{{ReadyHTTP: "http://localhost:3000/"}, {ReadyTCP: "localhost:5432"}, {ReadyCmd: "pg_isready"}} {
		r.Cmd, r.Cwd, r.Key = "true", t.TempDir(), "-"
		got, err := d.normalize(r)
		if err != nil || got.CheckInSec == nil || *got.CheckInSec != model.DefaultCheckInSec || got.TimeoutSec != d.Config.MaxTimeoutSec {
			t.Fatalf("%+v: %v, check-in %v, timeout %d", r, err, got.CheckInSec, got.TimeoutSec)
		}
		if FinishedRunReusable(got) {
			t.Fatalf("%+v: a finished server would be reused", r)
		}
		r.TimeoutSec = 600
		if got, _ := d.normalize(r); got.CheckInSec != nil || got.TimeoutSec != 600 {
			t.Fatalf("explicit timeout: check-in %v, timeout %d", got.CheckInSec, got.TimeoutSec)
		}
	}
}
