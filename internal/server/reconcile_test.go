package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
)

// A node that comes back after its lease lapsed still runs a job the coordinator orphaned meanwhile, and that was
// cancelled since. The coordinator asks it what it runs and tells it to stop that job: nothing runs where no
// coordinator counts it.
func TestNodeBackAfterLapseStopsTheJobItStillRuns(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{LeaseSec: 1, LostGraceSec: -1})
	far := ownHomeNode(t, d, "far")
	v, err := d.Submit(req(t, "sleep 30"))
	if err != nil {
		t.Fatal(err)
	}
	far.SyncOnce() // start order
	far.SyncOnce() // launch report
	if s, _ := d.Status(v.ID); s.State != model.Running {
		t.Fatalf("not running: %s", s.State)
	}
	for i := 0; i < 200 && !proc.LockHeld(far.Paths.SupervisorLock(v.ID)); i++ {
		time.Sleep(10 * time.Millisecond) // its supervisor is up
	}

	// The node goes quiet past its lease (a frozen daemon, a closed lid): the coordinator orphans the job.
	d.mu.Lock()
	d.nodes["far"].lastSync = time.Now().Add(-time.Minute)
	d.expireLeasesLocked(d.Now())
	d.mu.Unlock()
	if s, _ := d.Status(v.ID); s.State != model.Orphaned {
		t.Fatalf("after the lapse: %s", s.State)
	}
	d.mu.Lock()
	d.jobs[v.ID].CancelRequested = true // the user gave up on it meanwhile
	d.mu.Unlock()

	// Back: the first answer asks for the node's inventory, the next one tells it to stop the job.
	far.SyncOnce()
	far.SyncOnce()
	deadline := time.Now().Add(10 * time.Second)
	for {
		far.SyncOnce()
		if st, ok, _ := far.Paths.ReadStatus(v.ID); ok && st.State.Terminal() {
			if st.State != model.Cancelled {
				t.Fatalf("the leftover ended %s, want cancelled", st.State)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the job the coordinator orphaned still runs on the node")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if s, _ := d.Status(v.ID); s.State != model.Orphaned {
		t.Fatalf("the coordinator's record changed: %s", s.State)
	}
}

// A cancel that reaches the node while the job is still being prepared (checkout, inputs) is kept: the start
// that follows must not remove the cancel file, so the supervisor stops the job at once.
func TestCancelBeforeTheStartIsKept(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{})
	far := ownHomeNode(t, d, "far")
	if far.pids == nil {
		far.pids, far.reported = map[string]int{}, map[string]bool{}
	}
	id := "20260101-000000-c0de"
	far.cancelReq = map[string]bool{id: true}
	if err := os.MkdirAll(far.Paths.JobDir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(far.Paths.Cancel(id), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l := far.start(StartOrder{ID: id, Spec: supervisor.Spec{Cmd: "sleep 30", Cwd: t.TempDir()}})
	if l.Err != "" {
		t.Fatal(l.Err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if st, ok, _ := far.Paths.ReadStatus(id); ok && st.State.Terminal() {
			if st.State != model.Cancelled {
				t.Fatalf("ended %s, want cancelled", st.State)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a job cancelled before its start ran on")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A writer waiting on readers of a shared lock is not overtaken by readers that come after it.
func TestWriterIsNotOvertakenByLaterReaders(t *testing.T) {
	d, a := coordinatorOnly(t, Config{})
	lock := func(mode model.LockMode) []model.Lock { return []model.Lock{{Name: "db", Mode: mode}} }
	sub := func(cmd string, mode model.LockMode) string {
		r := req(t, cmd)
		r.Locks = lock(mode)
		v, err := d.Submit(r)
		if err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	stop := make(chan struct{})
	defer close(stop)
	a.Every = 20 * time.Millisecond
	go a.Run(stop)
	r1 := sub("sleep 1", model.Shared)
	time.Sleep(300 * time.Millisecond) // r1 holds the lock
	w := sub("echo writer", model.Exclusive)
	r2 := sub("echo late reader", model.Shared)
	for _, id := range []string{r1, w, r2} {
		waitDone(t, d, id)
	}
	vw, _ := d.Status(w)
	vr, _ := d.Status(r2)
	if vr.StartedAt.Before(*vw.StartedAt) {
		t.Fatalf("the later reader started at %s, before the waiting writer at %s", vr.StartedAt, vw.StartedAt)
	}
}

// A start order lost on the way (a coordinator restarted right after sending it) leaves the job assigned to a node
// that never heard of it. The node says so, and the coordinator queues the job again instead of orphaning it.
func TestLostStartOrderIsQueuedAgain(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{OrphanGraceSec: 1})
	far := ownHomeNode(t, d, "far")
	v, err := d.Submit(req(t, "echo ran"))
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	if j := d.jobs[v.ID]; j.State != model.Running || j.Node != "far" {
		d.mu.Unlock()
		t.Fatalf("not assigned: %s on %q", j.State, j.Node)
	}
	delete(d.starts, v.ID) // the order went astray
	d.mu.Unlock()
	deadline := time.Now().Add(15 * time.Second)
	for {
		far.SyncOnce()
		s, _ := d.Status(v.ID)
		if s.State.Terminal() {
			if s.State != model.Succeeded {
				t.Fatalf("ended %s (%s), want it run again", s.State, s.KillReason)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %s", s.State)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A job that ends while the coordinator is away keeps the end time its node saw, not the time the coordinator
// heard of it.
func TestJobEndedDuringAnOutageKeepsItsEndTime(t *testing.T) {
	var mu sync.Mutex
	var skew time.Duration
	d := newDaemonWith(t, Config{LeaseSec: 3600, NoLocalNode: true}, func(d *Daemon) {
		d.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return time.Now().Add(skew) } // set before its goroutines start
	})
	far := ownHomeNode(t, d, "far")
	v, err := d.Submit(req(t, "echo done"))
	if err != nil {
		t.Fatal(err)
	}
	far.SyncOnce() // start order
	var end time.Time
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if st, ok, _ := far.Paths.ReadStatus(v.ID); ok && st.State.Terminal() && st.FinishedAt != nil {
			end = *st.FinishedAt
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the job did not end on the node")
		}
	}
	mu.Lock()
	skew = 5 * time.Minute // the coordinator hears of it five minutes later
	mu.Unlock()
	for i := 0; i < 50; i++ {
		far.SyncOnce()
		if s, _ := d.Status(v.ID); s.State.Terminal() {
			if s.FinishedAt == nil || s.FinishedAt.Sub(end).Abs() > time.Second {
				t.Fatalf("finished at %v, the node ended it at %v", s.FinishedAt, end)
			}
			return
		}
	}
	t.Fatal("the coordinator never heard the outcome")
}

// A cancel stops a job that is still being checked out, where no supervisor sees the cancel file yet, and the job
// ends as cancelled, not as a failure of the remote.
func TestCancelStopsACheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as git")
	}
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	bin := t.TempDir()
	started := filepath.Join(bin, "started")
	script := "#!/bin/sh\nfor a in \"$@\"; do if [ \"$a\" = fetch ]; then sleep 60 & touch '" + started + "'; wait; exit 1; fi; done\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	d, _ := coordinatorOnly(t, Config{})
	far := ownHomeNode(t, d, "far")
	far.Info = linuxNode("far", 4, nil)
	far.Info.Hostname = "far-host"
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() { far.Run(stop); close(stopped) }()
	stopOnce := sync.OnceFunc(func() { close(stop); <-stopped })
	defer stopOnce()
	r := req(t, "echo never")
	r.OriginHost = "near-host"
	r.Snapshot = &model.Snapshot{Head: "0123456789abcdef0123456789abcdef01234567", Rel: ".", Remote: "/srv/nowhere.git"}
	v, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the fetch to start", func() bool { _, err := os.Stat(started); return err == nil })
	if _, err := d.Cancel(v.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the cancelled checkout to end", func() bool { s, _ := d.Status(v.ID); return s.State.Terminal() })
	if s, _ := d.Status(v.ID); s.State != model.Cancelled {
		t.Fatalf("ended %s (%s), want cancelled", s.State, s.KillReason)
	}
	stopOnce()
	if len(far.Info.Access) > 0 || len(far.fetchFailed) > 0 {
		t.Fatalf("the cancel was held against the remote: %v", far.Info.Access)
	}
}
