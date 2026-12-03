package server

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
	"github.com/mr-wheelkers/daleq/internal/suptest"
)

// inProcess runs supervisors as goroutines; the "supervisor pid" is ours, so it always looks alive.
func inProcess(paths store.Paths, id string) (int, error) {
	go func() {
		opt := supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 300 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second}
		_ = suptest.Run(paths, id, opt)
	}()
	return os.Getpid(), nil
}

func newDaemon(t *testing.T, cfg Config) *Daemon {
	t.Helper()
	return newDaemonWith(t, cfg, nil)
}

// newDaemonWith is newDaemon with a chance to set the daemon up before it starts.
func newDaemonWith(t *testing.T, cfg Config, setup func(*Daemon)) *Daemon {
	t.Helper()
	suptest.Attach(t)
	if cfg.PollMillis == 0 {
		cfg.PollMillis = 30
	}
	d, err := New(store.Paths{Root: t.TempDir()}, cfg, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	d.SignalSupervisor = func(int) {} // the "supervisor" is this test process
	if setup != nil {
		setup(d)
	}
	d.Start()
	t.Cleanup(func() {
		for _, v := range d.List(0, true) {
			if v.State.Active() {
				d.Cancel(v.ID)
			}
		}
		time.Sleep(200 * time.Millisecond)
		d.Stop()
	})
	return d
}

func req(t *testing.T, cmd string) model.Request {
	return model.Request{Cmd: cmd, Cwd: t.TempDir(), Key: "-"}
}

func waitDone(t *testing.T, d *Daemon, id string) model.View {
	t.Helper()
	v, err := d.Wait(id, 20*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	if !v.State.Terminal() {
		t.Fatalf("%s still %s", id, v.State)
	}
	return v
}

func TestSubmitRunWaitWithTimestampsAndTail(t *testing.T) {
	d := newDaemon(t, Config{})
	v, err := d.Submit(req(t, "echo hello; echo world"))
	if err != nil {
		t.Fatal(err)
	}
	v = waitDone(t, d, v.ID)
	if v.State != model.Succeeded || v.ExitCode == nil || *v.ExitCode != 0 {
		t.Fatalf("%+v", v.Job)
	}
	if v.StartedAt == nil || v.FinishedAt == nil || v.FinishedAt.Before(*v.StartedAt) || v.StartedAt.Before(v.SubmittedAt) {
		t.Fatal("timestamps")
	}
	if !strings.Contains(v.Tail, "hello\nworld") {
		t.Fatalf("tail %q", v.Tail)
	}
	last := v.Events[len(v.Events)-1].What
	if !strings.HasPrefix(last, "finished: succeeded") {
		t.Fatal(last)
	}
	// Survives a daemon restart: the record is on disk.
	d2, err := New(d.Paths, Config{}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := d2.Status(v.ID)
	if err != nil || v2.State != model.Succeeded || v2.FinishedAt == nil {
		t.Fatalf("%v %+v", err, v2.Job)
	}
}

func TestWaitIsBounded(t *testing.T) {
	d := newDaemon(t, Config{})
	v, _ := d.Submit(req(t, "sleep 5"))
	start := time.Now()
	v, err := d.Wait(v.ID, 300*time.Millisecond, false)
	if err != nil || v.State.Terminal() || time.Since(start) > 2*time.Second {
		t.Fatalf("%v %s after %s", err, v.State, time.Since(start))
	}
	if v.State.ExitCode() != model.StillRunning {
		t.Fatal(v.State)
	}
}

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}
	return dir
}

func TestIdempotentResubmitAttachesAndForceReruns(t *testing.T) {
	d := newDaemon(t, Config{})
	dir := gitRepo(t)
	r := model.Request{Cmd: "sleep 0.5; echo once", Cwd: dir}
	a, _ := d.Submit(r)
	b, _ := d.Submit(r)
	if !b.Attached || b.ID != a.ID {
		t.Fatalf("active resubmit should attach: %s vs %s", a.ID, b.ID)
	}
	waitDone(t, d, a.ID)
	c, _ := d.Submit(r)
	if !c.Attached || c.ID != a.ID {
		t.Fatal("a finished success should be reused")
	}
	r.Force = true
	e, _ := d.Submit(r)
	if e.Attached || e.ID == a.ID {
		t.Fatal("force reruns")
	}
	waitDone(t, d, e.ID)
	// By key: status, cancel and wait accept it.
	s, err := d.Status(a.Key)
	if err != nil || s.ID != e.ID {
		t.Fatalf("key resolves to the latest: %v %s", err, s.ID)
	}
	// A failed run is not reused.
	f := model.Request{Cmd: "exit 3", Cwd: dir, Key: "flaky"}
	g, _ := d.Submit(f)
	waitDone(t, d, g.ID)
	h, _ := d.Submit(f)
	if h.Attached {
		t.Fatal("failures rerun")
	}
}

func TestCPUBudgetAndWeights(t *testing.T) {
	d := newDaemon(t, Config{CPUBudget: 2})
	heavy, _ := d.Submit(model.Request{Cmd: "sleep 1", Cwd: t.TempDir(), Key: "-", Weight: 2})
	light, _ := d.Submit(req(t, "true"))
	io, _ := d.Submit(model.Request{Cmd: "true", Cwd: t.TempDir(), Key: "-", Kind: model.IO})
	time.Sleep(200 * time.Millisecond)
	if s, _ := d.Status(light.ID); s.State != model.Queued || s.Position == nil {
		t.Fatalf("light should wait for the heavy job: %s", s.State)
	}
	if s := waitDone(t, d, io.ID); s.State != model.Succeeded {
		t.Fatal("IO jobs do not use the CPU budget")
	}
	waitDone(t, d, heavy.ID)
	if s := waitDone(t, d, light.ID); s.State != model.Succeeded {
		t.Fatal(s.State)
	}
}

func TestExclusiveAndSharedLocks(t *testing.T) {
	d := newDaemon(t, Config{CPUBudget: 8})
	lock := func(mode model.LockMode) []model.Lock { return []model.Lock{{Name: "node_modules", Mode: mode}} }
	r1 := model.Request{Cmd: "sleep 0.6", Cwd: t.TempDir(), Key: "-", Locks: lock(model.Shared)}
	r2 := r1
	r3 := model.Request{Cmd: "true", Cwd: t.TempDir(), Key: "-", Locks: lock(model.Exclusive)}
	a, _ := d.Submit(r1)
	b, _ := d.Submit(r2)
	c, _ := d.Submit(r3)
	time.Sleep(200 * time.Millisecond)
	sa, _ := d.Status(a.ID)
	sb, _ := d.Status(b.ID)
	sc, _ := d.Status(c.ID)
	if sa.State != model.Running || sb.State != model.Running || sc.State != model.Queued {
		t.Fatalf("shared together, exclusive waits: %s %s %s", sa.State, sb.State, sc.State)
	}
	vc := waitDone(t, d, c.ID)
	va := waitDone(t, d, a.ID)
	if vc.StartedAt.Before(*va.FinishedAt) {
		t.Fatal("exclusive started before the shared holder finished")
	}
}

func TestPriorityAndAging(t *testing.T) {
	d := newDaemon(t, Config{CPUBudget: 1, AgingMinutes: 1})
	clock := time.Now()
	var mu sync.Mutex
	d.mu.Lock() // the daemon's own goroutines read d.Now under its lock
	d.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	d.mu.Unlock()
	blocker, _ := d.Submit(req(t, "sleep 0.5"))
	old, _ := d.Submit(model.Request{Cmd: "true", Cwd: t.TempDir(), Key: "-", Priority: 0})
	mu.Lock()
	clock = clock.Add(3 * time.Minute) // `old` has aged 3 points
	mu.Unlock()
	urgent, _ := d.Submit(model.Request{Cmd: "true", Cwd: t.TempDir(), Key: "-", Priority: 2})
	if s, _ := d.Status(old.ID); s.Position == nil || *s.Position != 0 {
		t.Fatalf("aged job should be first: %+v", s.Position)
	}
	waitDone(t, d, blocker.ID)
	vo := waitDone(t, d, old.ID)
	vu := waitDone(t, d, urgent.ID)
	if vu.Seq < vo.Seq || vu.StartedAt.Before(*vo.StartedAt) {
		t.Fatal("aging should have put the old job first")
	}
}

func TestCancelQueuedRunningAndByKey(t *testing.T) {
	d := newDaemon(t, Config{CPUBudget: 1})
	run, _ := d.Submit(req(t, "sleep 30"))
	queued, _ := d.Submit(model.Request{Cmd: "true", Cwd: t.TempDir(), Key: "later"})
	if v, _ := d.Cancel("later"); v.State != model.Cancelled || v.ID != queued.ID {
		t.Fatalf("cancel by key: %s", v.State)
	}
	time.Sleep(100 * time.Millisecond)
	d.Cancel(run.ID)
	v := waitDone(t, d, run.ID)
	if v.State != model.Cancelled || v.FinishedAt == nil {
		t.Fatal(v.State)
	}
}

func TestWatchdogStatesReachTheJob(t *testing.T) {
	d := newDaemon(t, Config{})
	zero := 1
	idle, _ := d.Submit(model.Request{Cmd: "sleep 30", Cwd: t.TempDir(), Key: "-", IdleTimeoutSec: &zero})
	to, _ := d.Submit(model.Request{Cmd: "while :; do echo x; sleep 0.1; done", Cwd: t.TempDir(), Key: "-", TimeoutSec: 1})
	fail, _ := d.Submit(model.Request{Cmd: "echo 'npm ERR! broken'; sleep 30", Cwd: t.TempDir(), Key: "-", FailOn: "npm ERR!"})
	if v := waitDone(t, d, idle.ID); v.State != model.IdleKilled || v.State.ExitCode() != 3 {
		t.Fatal(v.State)
	}
	if v := waitDone(t, d, to.ID); v.State != model.TimedOut {
		t.Fatal(v.State)
	}
	if v := waitDone(t, d, fail.ID); v.State != model.Failed || !strings.Contains(v.KillReason, "npm ERR") {
		t.Fatal(v.State, v.KillReason)
	}
}

func TestReadyOnAndWaitUntilReady(t *testing.T) {
	d := newDaemon(t, Config{})
	v, _ := d.Submit(model.Request{Cmd: "sleep 0.2; echo 'Listening on http://localhost:3000'; sleep 30", Cwd: t.TempDir(),
		Key: "-", Kind: model.IO, ReadyOn: "Listening on"})
	r, err := d.Wait(v.ID, 10*time.Second, true)
	if err != nil || r.State != model.Ready || r.ReadyAt == nil {
		t.Fatalf("%v %s", err, r.State)
	}
}

func TestLogsByOffsetAndTail(t *testing.T) {
	d := newDaemon(t, Config{})
	v, _ := d.Submit(req(t, "for i in 1 2 3 4 5; do echo line$i; done"))
	waitDone(t, d, v.ID)
	c, err := d.Logs(v.ID, 0, 12, 0)
	if err != nil || c.Text != "line1\nline2\n" || c.NextOffset != 12 || c.EOF {
		t.Fatalf("%v %+v", err, c)
	}
	c2, _ := d.Logs(v.ID, c.NextOffset, 0, 0)
	if !strings.HasPrefix(c2.Text, "line3\nline4\nline5\n") || !c2.EOF {
		t.Fatalf("%+v", c2)
	}
	tail, _ := d.Logs(v.ID, 0, 0, 2)
	if !strings.Contains(tail.Text, "line5") || strings.Contains(tail.Text, "line3") {
		t.Fatalf("%q", tail.Text)
	}
}

func TestOrphanedWhenSupervisorVanishes(t *testing.T) {
	p := store.Paths{Root: t.TempDir()}
	gone := func(store.Paths, string) (int, error) { return 999999, nil } // no such process, writes no status
	d, _ := New(p, Config{PollMillis: 30, OrphanGraceSec: 1}, gone)
	d.Start()
	defer d.Stop()
	v, _ := d.Submit(req(t, "true"))
	v = waitDone(t, d, v.ID)
	if v.State != model.Orphaned || v.State.ExitCode() != 4 {
		t.Fatal(v.State)
	}
}

func TestBadRequests(t *testing.T) {
	d := newDaemon(t, Config{})
	for _, r := range []model.Request{
		{Cmd: "", Cwd: t.TempDir()},
		{Cmd: "true", Cwd: "relative"},
		{Cmd: "true", Cwd: "/nonexistent-dir-xyz"},
		{Cmd: "true", Cwd: t.TempDir(), Kind: "gpu"},
		{Cmd: "true", Cwd: t.TempDir(), FailOn: "("},
		{Cmd: "true", Cwd: t.TempDir(), Schema: 99},
	} {
		if _, err := d.Submit(r); err == nil {
			t.Errorf("accepted %+v", r)
		}
	}
}

func TestNotifyRunsOnceWithJobEnvironmentAndRetries(t *testing.T) {
	d := newDaemon(t, Config{})
	out := t.TempDir() + "/notified"
	v, _ := d.Submit(model.Request{Cmd: "exit 3", Cwd: t.TempDir(), Key: "-", Label: "lbl",
		Notify: suptest.HostEcho("$DALEQ_ID $DALEQ_STATE $DALEQ_EXIT $DALEQ_LABEL", out)})
	waitDone(t, d, v.ID)
	var data []byte
	for i := 0; i < 100 && len(data) == 0; i++ {
		time.Sleep(50 * time.Millisecond)
		data, _ = os.ReadFile(out)
	}
	if strings.TrimSpace(string(data)) != v.ID+" failed 3 lbl" {
		t.Fatalf("%q", data)
	}
	time.Sleep(300 * time.Millisecond)
	if data, _ = os.ReadFile(out); strings.Count(string(data), "\n") != 1 {
		t.Fatalf("notified more than once: %q", data)
	}
	s, _ := d.Status(v.ID)
	if s.Notify == nil || s.Notify.DoneAt == nil || s.Notify.Attempts != 1 {
		t.Fatalf("%+v", s.Notify)
	}

	f, _ := d.Submit(model.Request{Cmd: "true", Cwd: t.TempDir(), Key: "-", Notify: "exit 1"})
	waitDone(t, d, f.ID)
	for i := 0; i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
		if s, _ := d.Status(f.ID); s.Notify != nil && s.Notify.Attempts == 1 {
			if s.Notify.DoneAt != nil || s.Notify.NextAt == nil || s.Notify.NextAt.Sub(time.Now()) < 50*time.Second {
				t.Fatalf("a failed notify is retried later: %+v", s.Notify)
			}
			return
		}
	}
	t.Fatal("notify never attempted")
}

func TestReuseNeedsAKnownUnchangedTree(t *testing.T) {
	d := newDaemon(t, Config{})
	plain := t.TempDir() // not a git work tree: no fingerprint, so a finished success is never reused
	r := model.Request{Cmd: "cat input", Cwd: plain}
	os.WriteFile(filepath.Join(plain, "input"), []byte("v1"), 0o644)
	a, _ := d.Submit(r)
	waitDone(t, d, a.ID)
	if b, _ := d.Submit(r); b.Attached {
		t.Fatal("reused a success without knowing the tree")
	}

	repo := gitRepo(t)
	sub := filepath.Join(repo, "pkg")
	os.Mkdir(sub, 0o755)
	os.WriteFile(filepath.Join(sub, "new.go"), []byte("v1"), 0o644)
	r = model.Request{Cmd: "true", Cwd: sub}
	c, _ := d.Submit(r)
	waitDone(t, d, c.ID)
	if e, _ := d.Submit(r); !e.Attached {
		t.Fatal("unchanged tree should reuse")
	}
	os.WriteFile(filepath.Join(sub, "new.go"), []byte("v2"), 0o644) // an untracked file, edited, from a subdirectory
	if f, _ := d.Submit(r); f.Attached {
		t.Fatal("edited untracked file must rerun")
	}
}

func TestFinishedServersAndPollsRunAgain(t *testing.T) {
	d := newDaemon(t, Config{})
	repo := gitRepo(t)
	os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("dl.bin\n"), 0o644) // the download must not change the tree
	for _, c := range []struct {
		name  string
		r     model.Request
		reuse bool
	}{
		{"build", model.Request{Cmd: "echo built", Cwd: repo}, true},
		{"server", model.Request{Cmd: "echo up; echo ssh ready", Cwd: repo, Kind: model.IO, ReadyOn: "ssh ready"}, false},
		{"poll", model.Request{Cmd: "echo polled", Cwd: repo, Kind: model.IO}, false},
		{"download", model.Request{Cmd: "echo x > dl.bin", Cwd: repo, Kind: model.IO, Outputs: []string{"dl.bin"}}, true},
	} {
		a, err := d.Submit(c.r)
		if err != nil {
			t.Fatal(err)
		}
		waitDone(t, d, a.ID)
		if s, _ := d.Status(a.ID); s.State != model.Succeeded {
			t.Fatalf("%s: %s", c.name, s.State)
		}
		if b, _ := d.Submit(c.r); b.Attached != c.reuse {
			t.Errorf("%s: resubmit after success attached=%v, want %v", c.name, b.Attached, c.reuse)
		}
	}
}

func TestShrunkBudgetDoesNotWedgeThePool(t *testing.T) {
	d := newDaemon(t, Config{CPUBudget: 8})
	d.mu.Lock()
	d.Config.CPUBudget = 2 // as after a restart with a smaller cpu_budget
	d.mu.Unlock()
	heavy, _ := d.Submit(model.Request{Cmd: "true", Cwd: t.TempDir(), Key: "-"})
	d.mu.Lock()
	d.jobs[heavy.ID].Request.Weight = 8
	d.mu.Unlock()
	if v := waitDone(t, d, heavy.ID); v.State != model.Succeeded {
		t.Fatal(v.State)
	}
}

func TestReadyServerIsNotIdleKilled(t *testing.T) {
	d := newDaemon(t, Config{})
	one := 1
	v, _ := d.Submit(model.Request{Cmd: "echo listening; sleep 3; echo bye", Cwd: t.TempDir(), Key: "-", Kind: model.IO,
		ReadyOn: "listening", IdleTimeoutSec: &one})
	if v := waitDone(t, d, v.ID); v.State != model.Succeeded || v.ReadyAt == nil {
		t.Fatalf("%s %s", v.State, v.KillReason)
	}
}

func TestErrorKinds(t *testing.T) {
	d := newDaemon(t, Config{})
	if _, err := d.Status("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := d.Submit(model.Request{Cmd: "true", Cwd: "/nonexistent-xyz"}); !errors.Is(err, ErrBadRequest) {
		t.Fatal(err)
	}
	if r := d.Handle(Request{Op: OpStatus, Ref: "nope"}); r.Code != "not_found" {
		t.Fatal(r.Code)
	}
}

func TestOneDaemonPerHome(t *testing.T) {
	root, _ := os.MkdirTemp("", "tl")
	defer os.RemoveAll(root)
	p := store.Paths{Root: root}
	a, _ := New(p, Config{}, inProcess)
	b, _ := New(p, Config{}, inProcess)
	la, err := a.Serve(filepath.Join(root, "a.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer la.Close()
	if _, err := b.Serve(filepath.Join(root, "b.sock")); err == nil {
		t.Fatal("a second daemon on the same home must be refused, whatever its socket")
	}
}

func TestPingReportsBuild(t *testing.T) {
	d := newDaemon(t, Config{})
	res := d.Handle(Request{Schema: model.SchemaVersion, Op: OpPing})
	if !res.OK || res.Version != Version || res.Build != Build() || res.Schema != model.SchemaVersion || res.Pid != os.Getpid() {
		t.Fatalf("ping = %+v", res)
	}
}

func TestToolUpgradeRerunsAFinishedSuccess(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	d := newDaemon(t, Config{})
	repo := gitRepo(t)
	r := model.Request{Cmd: "true", Cwd: repo, Needs: []string{"git"}}
	a, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	if v := waitDone(t, d, a.ID); v.State != model.Succeeded {
		t.Fatalf("%s: %s", v.State, v.Waiting)
	}
	d.mu.Lock()
	have := d.jobs[a.ID].Tools["git"]
	d.mu.Unlock()
	if have == "" {
		t.Fatal("the job did not record the git version it ran with")
	}
	if b, _ := d.Submit(r); !b.Attached {
		t.Fatal("same tools, same tree: should reuse")
	}
	d.mu.Lock()
	d.jobs[a.ID].Tools["git"] = "0.0.1" // as if git was upgraded since
	d.mu.Unlock()
	c, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	if c.Attached || c.ToolsChanged != "git 0.0.1 → "+have {
		t.Fatalf("attached=%v tools_changed=%q", c.Attached, c.ToolsChanged)
	}
	waitDone(t, d, c.ID)
	if e, _ := d.Submit(r); !e.Attached || e.ID != c.ID {
		t.Fatalf("the rerun is the new result to reuse: attached=%v id=%s", e.Attached, e.ID)
	}
}

func TestUserKeysBelongToADirectory(t *testing.T) {
	d := newDaemon(t, Config{})
	a, b := t.TempDir(), t.TempDir()
	ja, err := d.Submit(model.Request{Cmd: "sleep 2", Cwd: a, Key: "build"})
	if err != nil {
		t.Fatal(err)
	}
	jb, err := d.Submit(model.Request{Cmd: "sleep 2", Cwd: b, Key: "build"})
	if err != nil || jb.Attached || jb.ID == ja.ID {
		t.Fatalf("another directory with the same key is another job: %v %+v", err, jb.Job)
	}
	again, err := d.Submit(model.Request{Cmd: "sleep 2", Cwd: a, Key: "build"})
	if err != nil || !again.Attached || again.ID != ja.ID {
		t.Fatalf("same directory and command attaches: %v %+v", err, again.Job)
	}
	if _, err := d.Submit(model.Request{Cmd: "sleep 3", Cwd: a, Key: "build"}); err == nil || !strings.Contains(err.Error(), "different command") {
		t.Fatalf("a running job's key with another command: %v", err)
	}
}

func TestAttachingToARunOfOlderSourceSaysSo(t *testing.T) {
	d := newDaemon(t, Config{})
	dir := gitRepo(t)
	r := model.Request{Cmd: "sleep 2", Cwd: dir}
	a, _ := d.Submit(r)
	b, _ := d.Submit(r)
	if !b.Attached || b.SourceChanged {
		t.Fatalf("unchanged tree: %+v", b)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _ := d.Submit(r)
	if !c.Attached || c.ID != a.ID || !c.SourceChanged {
		t.Fatalf("changed tree: attached %v, source_changed %v", c.Attached, c.SourceChanged)
	}
}
