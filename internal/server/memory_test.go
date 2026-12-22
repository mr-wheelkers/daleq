package server

import (
	"runtime"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/model"
)

func memNode(totalMB, freeMB, budget int) *nodeLoad {
	return &nodeLoad{id: "pc", live: true, info: NodeInfo{ID: "pc", MemoryMB: totalMB, FreeMB: freeMB, CPUBudget: budget}}
}

func finished(seq int64, task, cwd string, peak int) *model.Job {
	return &model.Job{Seq: seq, State: model.Succeeded, PeakMemoryMB: peak, Request: model.Request{Task: task, Cmd: "bash " + task + ".sh", Cwd: cwd}}
}

// The same task in two worktrees of a project is one kind of job; another project's task of that name is not.
func TestMemoryKeyJoinsWorktreesOfAProject(t *testing.T) {
	a := model.Request{Task: "check", Cmd: "bash check.sh a", Cwd: `E:\code\forge\.claude\worktrees\picture`}
	b := model.Request{Task: "check", Cmd: "bash check.sh b c", Cwd: `E:\code\forge\.claude\worktrees\unitlua`}
	c := model.Request{Task: "check", Cmd: "bash check.sh a", Cwd: `E:\code\other`}
	if memoryKey(a) != memoryKey(b) {
		t.Fatalf("worktrees differ: %q, %q", memoryKey(a), memoryKey(b))
	}
	if memoryKey(a) == memoryKey(c) {
		t.Fatal("two projects share a key")
	}
	a.Snapshot, c.Snapshot = &model.Snapshot{Remote: "https://x/forge.git"}, &model.Snapshot{Remote: "https://x/forge.git"}
	if memoryKey(a) != memoryKey(c) {
		t.Fatal("one remote, two keys")
	}
}

// A kind of job is planned by the largest of its last three runs: one small run does not undo a big one, and a
// peak from long ago is let go.
func TestMemoryIsRememberedFromTheLastRuns(t *testing.T) {
	cwd := "/src/forge"
	d := &Daemon{jobs: map[string]*model.Job{
		"1": finished(1, "check", cwd, 30000), // older than the last three
		"2": finished(2, "check", cwd, 9000),
		"3": finished(3, "check", cwd, 12000),
		"4": finished(4, "check", cwd, 400),
		"5": finished(5, "det", cwd, 1300),
		"6": {Seq: 6, State: model.Running, PeakMemoryMB: 99000, Request: model.Request{Task: "check", Cwd: cwd}},
	}}
	known := d.memoryKnownLocked()
	if got := known[memoryKey(model.Request{Task: "check", Cwd: cwd})]; got != 12000 {
		t.Fatalf("check: %d MB, want 12000", got)
	}
	if got := known[memoryKey(model.Request{Task: "det", Cwd: cwd})]; got != 1300 {
		t.Fatalf("det: %d MB, want 1300", got)
	}
}

func TestMemoryNeedComesFromTheRequestThenHistoryThenAGuess(t *testing.T) {
	n := memNode(32000, 20000, 24)
	r := model.Request{Task: "check", Cwd: "/src/forge", Kind: model.CPU, Weight: 8}
	known := map[string]int{memoryKey(r): 15000}
	if mb, from := memoryNeed(r, known, n, 0); mb != 15000 || from != "measured" {
		t.Fatalf("history: %d %s", mb, from)
	}
	if mb, from := memoryNeed(r, nil, n, 0); mb != 8*1024 || from != "guessed" {
		t.Fatalf("guess: %d %s", mb, from)
	}
	r.MemoryMB = 500
	if mb, from := memoryNeed(r, known, n, 0); mb != 500 || from != "asked" {
		t.Fatalf("asked: %d %s", mb, from)
	}
	// 64 cores and 32 GB: a guess of 1 GB per unit would never let the budget fill.
	small := memNode(32000, 20000, 64)
	if mb, _ := memoryNeed(model.Request{Kind: model.CPU, Weight: 64}, nil, small, 0); mb > 32000*memoryShare/100 {
		t.Fatalf("a full-budget job is guessed at %d MB on a 32000 MB node", mb)
	}
	if mb, _ := memoryNeed(model.Request{Kind: model.IO}, nil, n, 0); mb != memoryPerIOJob {
		t.Fatalf("io: %d", mb)
	}
}

func TestJobsAreHeldBackForMemory(t *testing.T) {
	d := &Daemon{}
	r := model.Request{Kind: model.CPU, Weight: 8}

	// Two jobs that each took 15 GB do not run side by side with a third on 32 GB.
	n := memNode(32000, 25000, 24)
	n.jobs, n.mem = 1, 15000
	if why := d.memoryWait(n, r, 15000, "measured"); !strings.Contains(why, "waiting for memory on pc") || !strings.Contains(why, "it took 15000 MB") {
		t.Fatalf("15000 beside 15000 of 32000: %q", why)
	}
	if why := d.memoryWait(n, r, 12000, "measured"); why != "" {
		t.Fatalf("12000 beside 15000 of 32000 should start: %q", why)
	}

	// Planned memory fits, but the machine is full right now (other programs, or a job past its usual size).
	n = memNode(32000, 2000, 24)
	n.jobs, n.mem = 1, 4000
	if why := d.memoryWait(n, r, 8000, "guessed"); !strings.Contains(why, "2000 MB free") {
		t.Fatalf("little free memory: %q", why)
	}

	// A job that just started has not taken its memory yet: what was set aside for it is not free.
	n = memNode(32000, 20000, 24)
	n.jobs, n.mem, n.started = 1, 12000, 12000
	if why := d.memoryWait(n, r, 10000, "measured"); !strings.Contains(why, "8000 MB free") {
		t.Fatalf("free memory minus what just started: %q", why)
	}

	// Alone on the node a job always starts, even one that took more than the machine has.
	n = memNode(32000, 1000, 24)
	if why := d.memoryWait(n, r, 40000, "measured"); why != "" {
		t.Fatalf("alone on the node: %q", why)
	}

	// A node that does not know its memory is not accounted.
	n = memNode(0, 0, 24)
	n.jobs, n.mem = 3, 99999
	if why := d.memoryWait(n, r, 5000, "measured"); why != "" {
		t.Fatalf("unknown memory: %q", why)
	}
}

// "memory": "off" leaves only what jobs ask for themselves, as before.
func TestMemoryOffCountsOnlyWhatJobsAskFor(t *testing.T) {
	d := &Daemon{Config: Config{Memory: "off"}}
	n := memNode(32000, 500, 24)
	n.jobs, n.mem = 2, 30000
	if why := d.memoryWait(n, model.Request{Kind: model.CPU}, 15000, "measured"); why != "" {
		t.Fatalf("off, measured: %q", why)
	}
	if why := d.memoryWait(n, model.Request{Kind: model.CPU, MemoryMB: 4000}, 4000, "asked"); !strings.Contains(why, "30000 of 32000 MB in use") {
		t.Fatalf("off, asked: %q", why)
	}
}

// A running job counts for what was set aside, or for more once it took more.
func TestRunningJobHoldsItsMemory(t *testing.T) {
	j := &model.Job{MemoryHeldMB: 8000, PeakMemoryMB: 2000}
	if memoryHeld(j) != 8000 {
		t.Fatalf("held %d", memoryHeld(j))
	}
	j.PeakMemoryMB = 21000
	if memoryHeld(j) != 21000 {
		t.Fatalf("held %d after growing", memoryHeld(j))
	}
}

// A job's peak memory is measured while it runs and kept with it, and the next job of its kind has that much
// set aside when it starts.
func TestPeakMemoryIsMeasuredAndSetAsideNextTime(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("memory is not measured on " + runtime.GOOS)
	}
	d := newDaemon(t, Config{})
	r := req(t, "sleep 3")
	v, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	v = waitDone(t, d, v.ID)
	if v.State != model.Succeeded {
		t.Fatalf("%s: %s", v.State, v.Tail)
	}
	if v.PeakMemoryMB <= 0 {
		t.Fatalf("no peak memory measured for a job that ran 3 s: %+v", v.Job)
	}
	r.Key = "again"
	v2, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	v2 = waitDone(t, d, v2.ID)
	if v2.MemoryHeldMB != v.PeakMemoryMB {
		t.Fatalf("set aside %d MB, the run before took %d", v2.MemoryHeldMB, v.PeakMemoryMB)
	}
}

// A job takes another amount of memory on another machine (OS, toolchain, how it is counted): a node plans by its
// own runs, and by those of other nodes only for a kind of job it never ran.
func TestMemoryIsRememberedPerNode(t *testing.T) {
	cwd := "/src/forge"
	on := func(j *model.Job, node string) *model.Job { j.Node = node; return j }
	d := &Daemon{jobs: map[string]*model.Job{
		"1": on(finished(1, "big", cwd, 14025), "pc"),
		"2": on(finished(2, "big", cwd, 15700), "fedora"),
		"3": on(finished(3, "big", cwd, 15736), "fedora"),
		"4": on(finished(4, "big", cwd, 15563), "fedora"), // three later runs elsewhere do not push out pc's own
		"5": on(finished(5, "docs", cwd, 700), "fedora"),
	}}
	known := d.memoryKnownLocked()
	pc := memNode(32000, 20000, 24)
	for task, want := range map[string]int{"big": 14025, "docs": 700} {
		if mb, from := memoryNeed(model.Request{Task: task, Cwd: cwd, Weight: 8}, known, pc, 0); mb != want || from != "measured" {
			t.Errorf("%s on pc: %d MB (%s), want %d measured", task, mb, from, want)
		}
	}
}
