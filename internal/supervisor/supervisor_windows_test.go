//go:build windows

package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// The test binary doubles as a long-lived grandchild: DALEQ_SUP_HELPER=<dir> makes it write <dir>\<pid>.pid and
// sleep for a minute.
func TestMain(m *testing.M) {
	if dir := os.Getenv("DALEQ_SUP_HELPER"); dir != "" {
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.pid", os.Getpid())), nil, 0o644)
		time.Sleep(60 * time.Second)
		return
	}
	os.Exit(m.Run())
}

// grandchildSpec runs `start /b <helper>` before rest; the returned func lists the helpers' pids.
func grandchildSpec(t *testing.T, rest string) (Spec, func() []int) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	spec := Spec{Cmd: fmt.Sprintf(`start /b "" "%s" & %s`, exe, rest), Env: map[string]string{"DALEQ_SUP_HELPER": dir}}
	return spec, func() []int {
		m, _ := filepath.Glob(filepath.Join(dir, "*.pid"))
		var pids []int
		for _, f := range m {
			if pid, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".pid")); err == nil {
				pids = append(pids, pid)
			}
		}
		return pids
	}
}

func assertGone(t *testing.T, pids []int) {
	t.Helper()
	if len(pids) == 0 {
		t.Fatal("the grandchild never started")
	}
	for _, p := range pids {
		if proc.Alive(p) {
			t.Fatalf("grandchild %d is still alive", p)
		}
	}
}

func TestWindowsSuccessAndEnvironment(t *testing.T) {
	st, log, _ := run(t, Spec{Cmd: `echo ci=%CI% x=%X%`, Env: map[string]string{"X": "1"}}, nil)
	if st.State != model.Succeeded || *st.ExitCode != 0 || !strings.Contains(log, "ci=true x=1") {
		t.Fatalf("%+v\n%s", st, log)
	}
}

func TestWindowsFailureExitCode(t *testing.T) {
	st, _, _ := run(t, Spec{Cmd: "exit /b 7"}, nil)
	if st.State != model.Failed || *st.ExitCode != 7 {
		t.Fatalf("%+v", st)
	}
}

func TestWindowsWallClockTimeoutKillsTheTree(t *testing.T) {
	spec, pids := grandchildSpec(t, "ping -n 60 127.0.0.1")
	spec.TimeoutSec = 1
	st, log, d := run(t, spec, nil)
	if st.State != model.TimedOut || d > 6*time.Second || !strings.Contains(log, "timed out") {
		t.Fatalf("%+v after %s\n%s", st, d, log)
	}
	assertGone(t, pids())
	t.Logf("timed out and killed in %s", d)
}

func TestWindowsIdleWatchdog(t *testing.T) {
	st, _, d := run(t, Spec{Cmd: "echo start & ping -n 60 127.0.0.1 >nul", IdleTimeoutSec: 1}, nil)
	if st.State != model.IdleKilled || d > 5*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
}

func TestWindowsFailOn(t *testing.T) {
	st, _, d := run(t, Spec{Cmd: "echo ok & echo FATAL: disk full & ping -n 60 127.0.0.1 >nul", FailOn: "FATAL"}, nil)
	if st.State != model.Failed || d > 5*time.Second || !strings.Contains(st.KillReason, "disk full") {
		t.Fatalf("%+v after %s", st, d)
	}
}

func TestWindowsCancelFile(t *testing.T) {
	spec, pids := grandchildSpec(t, "ping -n 60 127.0.0.1 >nul")
	st, _, d := run(t, spec, func(p store.Paths) {
		time.Sleep(500 * time.Millisecond)
		os.WriteFile(p.Cancel("j"), nil, 0o644)
	})
	if st.State != model.Cancelled || d > 5*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
	assertGone(t, pids())
}

func TestWindowsGrandchildHoldingOutputDoesNotHang(t *testing.T) {
	spec, pids := grandchildSpec(t, "echo done")
	st, log, d := run(t, spec, nil)
	if st.State != model.Succeeded || d > 6*time.Second || !strings.Contains(log, "done") {
		t.Fatalf("%+v after %s\n%s", st, d, log)
	}
	assertGone(t, pids())
	t.Logf("finished in %s with the grandchild killed", d)
}
