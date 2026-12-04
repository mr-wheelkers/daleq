package server

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/blob"
	"github.com/mr-wheelkers/daleq/internal/model"
)

// flakyCoord is a coordinator the node cannot reach while err is set; otherwise it passes syncs on.
type flakyCoord struct {
	d     *Daemon
	calls atomic.Int32
	mu    sync.Mutex
	err   error
}

func (c *flakyCoord) fail(err error) { c.mu.Lock(); c.err = err; c.mu.Unlock() }

func (c *flakyCoord) Sync(r SyncRequest) (SyncResponse, error) {
	c.calls.Add(1)
	c.mu.Lock()
	err := c.err
	c.mu.Unlock()
	if err != nil {
		return SyncResponse{}, err
	}
	return c.d.Sync(r), nil
}
func (c *flakyCoord) Blob(sha string) (io.ReadCloser, error) { return direct{c.d}.Blob(sha) }
func (c *flakyCoord) PutBlob(s blob.Store, sha string) error { return direct{c.d}.PutBlob(s, sha) }

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *logLines) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, s := range l.lines {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

// A node that cannot reach its coordinator backs off instead of retrying every poll, logs the failure once (and
// again only when it changes), and says once when syncs work again.
func TestUnreachableCoordinatorBacksOffAndLogsOnce(t *testing.T) {
	d, a := coordinatorOnly(t, Config{})
	coord := &flakyCoord{d: d}
	var log logLines
	a.Coord, a.Logf = coord, log.logf
	a.Every, a.MaxBackoff = 10*time.Millisecond, 80*time.Millisecond
	down := errors.New("the coordinator at 10.0.0.2:7787 is unreachable (dial tcp 10.0.0.2:7787: connect: no route to host)")
	coord.fail(down)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { a.Run(stop); close(done) }()
	defer func() { close(stop); <-done }()

	time.Sleep(700 * time.Millisecond)
	// Without backoff that is ~70 syncs; with it 10, 20, 40, then every 80ms: about 10.
	if n := coord.calls.Load(); n > 16 || n < 3 {
		t.Fatalf("%d syncs in 700ms", n)
	}
	if n := log.count("sync failed: " + down.Error()); n != 1 {
		t.Fatalf("logged %d times: %q", n, log.lines)
	}
	coord.fail(errors.New("the coordinator at 10.0.0.2:7787 is unreachable (connection refused)"))
	waitFor(t, "the new failure logged", func() bool { return log.count("connection refused") == 1 })

	coord.fail(nil)
	waitFor(t, "recovery logged", func() bool { return log.count("sync works again") == 1 })
	before := coord.calls.Load()
	time.Sleep(200 * time.Millisecond)
	if n := coord.calls.Load() - before; n < 10 { // back to every 10ms
		t.Fatalf("only %d syncs in 200ms after recovery", n)
	}
	if n := log.count("sync failed"); n != 2 {
		t.Fatalf("%q", log.lines)
	}
}

func TestSyncBackoffDoublesUpToTheCap(t *testing.T) {
	a := &NodeAgent{Every: 500 * time.Millisecond}
	var got []time.Duration
	for a.failures = 0; a.failures <= 8; a.failures++ {
		got = append(got, a.wait())
	}
	want := []time.Duration{500, 500, 1000, 2000, 4000, 8000, 16000, 30000, 30000}
	for i := range want {
		if got[i] != want[i]*time.Millisecond {
			t.Fatalf("after %d failures: %v (all: %v)", i, got[i], got)
		}
	}
	// While the lease may still be saved, the pause stays under a quarter of it.
	a.failingSince, a.lease = time.Now(), 20*time.Second
	if w := a.wait(); w != 5*time.Second {
		t.Fatal(w)
	}
	a.removed = true
	if w := a.wait(); w != time.Minute {
		t.Fatal(w)
	}
}

// A job pinned to a node that stopped syncing says why it waits: the node's daemon cannot reach the coordinator (or
// is down), and the job starts once it syncs again.
func TestPinnedJobSaysItsNodeCannotReachTheCoordinator(t *testing.T) {
	d, a := coordinatorOnly(t, Config{LeaseSec: 1})
	a.SyncOnce()
	waitFor(t, "lease lapsed", func() bool { ns := d.Nodes(); return len(ns) == 1 && ns[0].Lost })
	r := req(t, "echo hi")
	r.Node = "n1"
	v, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "waiting", func() bool { s, _ := d.Status(v.ID); return s.Waiting != "" })
	s, _ := d.Status(v.ID)
	for _, want := range []string{"n1 is not reporting (no sync since ", "cannot reach the coordinator", "daemon.log on n1",
		"pinned there"} {
		if s.State != model.Queued || !strings.Contains(s.Waiting, want) {
			t.Fatalf("%s %q lacks %q", s.State, s.Waiting, want)
		}
	}
	stop := make(chan struct{}) // back: it starts there
	defer close(stop)
	a.Every = 30 * time.Millisecond
	go a.Run(stop)
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded || v.Node != "n1" {
		t.Fatalf("%s on %q", v.State, v.Node)
	}
}

// A failure that goes on the same way is logged again only now and then, with how long it has lasted.
func TestLastingSyncFailureIsLoggedAgainNowAndThen(t *testing.T) {
	var log logLines
	a := &NodeAgent{Info: NodeInfo{ID: "mac"}, Every: time.Second, Logf: log.logf, failingSince: time.Now().Add(-time.Hour)}
	err := errors.New("the coordinator at 10.0.0.2:7787 is unreachable (dial tcp 10.0.0.2:7787: connect: no route to host)")
	for i := 0; i < 50; i++ {
		a.noteSyncFailure(err)
	}
	if n := log.count("sync failed"); n != 1 {
		t.Fatalf("%q", log.lines)
	}
	a.failLogged = time.Now().Add(-syncLogEvery)
	a.noteSyncFailure(err)
	if n := log.count("(still, after 51 attempts since "); n != 1 {
		t.Fatalf("%q", log.lines)
	}
	a.noteSyncWorks()
	if n := log.count("node mac: sync works again, after 51 failed attempts over 1h0m"); n != 1 {
		t.Fatalf("%q", log.lines)
	}
}
