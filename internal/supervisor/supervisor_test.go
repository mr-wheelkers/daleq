//go:build !windows

package supervisor

import (
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

func fast() Options {
	return Options{Tick: 50 * time.Millisecond, KillGrace: 500 * time.Millisecond, StatusEvery: 100 * time.Millisecond, DrainTimeout: time.Second}
}

func run(t *testing.T, spec Spec, during func(p store.Paths)) (model.Status, string, time.Duration) {
	t.Helper()
	p := store.Paths{Root: t.TempDir()}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	if spec.Cwd == "" {
		spec.Cwd = t.TempDir()
	}
	if spec.TimeoutSec == 0 {
		spec.TimeoutSec = 30
	}
	if err := store.WriteJSON(p.Spec("j"), spec); err != nil {
		t.Fatal(err)
	}
	if during != nil {
		go during(p)
	}
	start := time.Now()
	if err := Run(p, "j", fast()); err != nil {
		t.Fatal(err)
	}
	st, ok, err := p.ReadStatus("j")
	if !ok || err != nil {
		t.Fatalf("no status: %v", err)
	}
	log, _ := os.ReadFile(p.Log("j"))
	return st, string(log), time.Since(start)
}

func TestSuccessAndEnvironment(t *testing.T) {
	st, log, _ := run(t, Spec{Cmd: `echo "ci=$CI x=$X"; read line || echo stdin-closed`, Env: map[string]string{"X": "1"}}, nil)
	if st.State != model.Succeeded || *st.ExitCode != 0 {
		t.Fatalf("%+v", st)
	}
	if !strings.Contains(log, "ci=true x=1") || !strings.Contains(log, "stdin-closed") {
		t.Fatal(log)
	}
	if st.FinishedAt == nil || st.FinishedAt.Before(st.StartedAt) {
		t.Fatalf("timestamps %+v", st)
	}
}

func TestFailureExitCode(t *testing.T) {
	st, _, _ := run(t, Spec{Cmd: "exit 7"}, nil)
	if st.State != model.Failed || *st.ExitCode != 7 {
		t.Fatalf("%+v", st)
	}
}

func TestWallClockTimeoutKillsTheTree(t *testing.T) {
	st, log, d := run(t, Spec{Cmd: "sleep 60 & while :; do echo tick; sleep 0.2; done", TimeoutSec: 1}, nil)
	if st.State != model.TimedOut || d > 6*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
	if !strings.Contains(log, "timed out") {
		t.Fatal(log)
	}
}

func TestIdleWatchdogKillsSilentCommand(t *testing.T) {
	st, _, d := run(t, Spec{Cmd: "echo start; sleep 60", IdleTimeoutSec: 1}, nil)
	if st.State != model.IdleKilled || d > 5*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
	if !strings.Contains(st.KillReason, "no output") {
		t.Fatal(st.KillReason)
	}
}

func TestIdleWatchdogSparesChattyCommand(t *testing.T) {
	st, _, _ := run(t, Spec{Cmd: "for i in 1 2 3 4 5 6 7 8 9 10; do echo $i; sleep 0.25; done", IdleTimeoutSec: 1}, nil)
	if st.State != model.Succeeded {
		t.Fatalf("%+v", st)
	}
}

func TestFailOnEndsEarly(t *testing.T) {
	st, _, d := run(t, Spec{Cmd: "echo ok; echo 'FATAL: disk full'; sleep 60", FailOn: "FATAL"}, nil)
	if st.State != model.Failed || d > 5*time.Second || !strings.Contains(st.KillReason, "disk full") {
		t.Fatalf("%+v after %s", st, d)
	}
}

func TestFailOnInLastLineBeforeExit(t *testing.T) {
	st, _, _ := run(t, Spec{Cmd: "printf 'error: nope'", FailOn: "^error:"}, nil)
	if st.State != model.Failed {
		t.Fatalf("%+v", st)
	}
}

func TestReadyOnKeepsRunning(t *testing.T) {
	var sawReady atomic.Bool
	st, _, _ := run(t, Spec{Cmd: "echo booting; sleep 0.3; echo 'listening on :3000'; sleep 1.5; echo bye", ReadyOn: "listening on"},
		func(p store.Paths) {
			for i := 0; i < 40; i++ {
				time.Sleep(50 * time.Millisecond)
				if s, ok, _ := p.ReadStatus("j"); ok && s.State == model.Ready && s.FinishedAt == nil {
					sawReady.Store(true)
					return
				}
			}
		})
	if !sawReady.Load() || st.State != model.Succeeded || st.ReadyAt == nil {
		t.Fatalf("ready seen=%v final=%+v", sawReady.Load(), st)
	}
}

func TestCancelFile(t *testing.T) {
	st, _, d := run(t, Spec{Cmd: "sleep 60"}, func(p store.Paths) {
		time.Sleep(300 * time.Millisecond)
		os.WriteFile(p.Cancel("j"), nil, 0o644)
	})
	if st.State != model.Cancelled || d > 5*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
}

func TestTermIgnoringCommandIsKilled(t *testing.T) {
	st, _, d := run(t, Spec{Cmd: "trap '' TERM; while :; do sleep 0.1; done", TimeoutSec: 1}, nil)
	if st.State != model.TimedOut || d > 6*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
}

func TestGrandchildHoldingOutputDoesNotHang(t *testing.T) {
	st, _, d := run(t, Spec{Cmd: "sleep 60 & echo done"}, nil)
	if st.State != model.Succeeded || d > 6*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
}

func TestBadCommandDirectory(t *testing.T) {
	p := store.Paths{Root: t.TempDir()}
	p.Ensure()
	store.WriteJSON(p.Spec("j"), Spec{Cmd: "true", Cwd: "/nonexistent/dir", TimeoutSec: 5})
	if err := Run(p, "j", fast()); err == nil {
		t.Fatal("expected an error")
	}
	st, ok, _ := p.ReadStatus("j")
	if !ok || st.State != model.Failed || st.Error == "" {
		t.Fatalf("%+v", st)
	}
}

func TestReadyJobIsNotIdleKilled(t *testing.T) {
	st, _, _ := run(t, Spec{Cmd: "echo listening; sleep 2", ReadyOn: "listening", IdleTimeoutSec: 1}, nil)
	if st.State != model.Succeeded || st.ReadyAt == nil {
		t.Fatalf("%+v", st)
	}
}

func TestOneSupervisorPerJob(t *testing.T) {
	p := store.Paths{Root: t.TempDir()}
	p.Ensure()
	store.WriteJSON(p.Spec("j"), Spec{Cmd: "sleep 1", Cwd: t.TempDir(), TimeoutSec: 5})
	done := make(chan error)
	go func() { done <- Run(p, "j", fast()) }()
	time.Sleep(200 * time.Millisecond)
	if err := Run(p, "j", fast()); err == nil {
		t.Fatal("a second supervisor for the same job must refuse")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestLogCapKeepsHeadAndTail(t *testing.T) {
	p := store.Paths{Root: t.TempDir()}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Cmd: `i=0; while [ $i -lt 20000 ]; do echo "line $i"; i=$((i+1)); done; echo done-marker`,
		Cwd: t.TempDir(), TimeoutSec: 30, LogCapBytes: 16 * 1024}
	if err := store.WriteJSON(p.Spec("j"), spec); err != nil {
		t.Fatal(err)
	}
	if err := Run(p, "j", fast()); err != nil {
		t.Fatal(err)
	}
	st, _, _ := p.ReadStatus("j")
	if st.State != model.Succeeded {
		t.Fatalf("%+v", st)
	}
	head, _ := os.ReadFile(p.Log("j"))
	if len(head) != 8*1024 || !strings.HasPrefix(string(head), "line 0\nline 1\n") {
		t.Fatalf("head is %d bytes", len(head))
	}
	if p.LogDropped("j") <= 0 || p.LogSize("j") < 100*1024 {
		t.Fatalf("dropped %d size %d", p.LogDropped("j"), p.LogSize("j"))
	}
	if tail := p.TailLines("j", 2); tail != "line 19999\ndone-marker" {
		t.Fatalf("tail %q", tail)
	}
}

func TestSupervisorWaitsOutABriefLockProbe(t *testing.T) {
	p := store.Paths{Root: t.TempDir()}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteJSON(p.Spec("j"), Spec{Cmd: "echo ok", Cwd: t.TempDir(), TimeoutSec: 30}); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(p.JobDir("j"), 0o755)
	// A liveness probe holds the lock just as the supervisor starts.
	release, err := proc.HoldLock(p.SupervisorLock("j"))
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(100 * time.Millisecond); release() }()
	if err := Run(p, "j", fast()); err != nil {
		t.Fatal(err)
	}
	if st, ok, _ := p.ReadStatus("j"); !ok || st.State != model.Succeeded {
		t.Fatalf("%+v", st)
	}
}
