package supervisor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// whenReady returns a `during` for run that records the status the first time the job is ready and still running.
func whenReady(seen *atomic.Pointer[model.Status]) func(store.Paths) {
	return func(p store.Paths) {
		for i := 0; i < 200; i++ {
			time.Sleep(20 * time.Millisecond)
			if s, ok, _ := p.ReadStatus("j"); ok && s.State == model.Ready && s.FinishedAt == nil {
				seen.Store(&s)
				return
			}
		}
	}
}

// running reports whether pid is a live process. A killed process nobody has collected yet (a zombie: its parent,
// the probe's shell, died with it, and a container's init may be slow to reap) still answers signals, so where
// there is a /proc its state is read.
func running(pid int) bool {
	if !proc.Alive(pid) {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	i := strings.LastIndexByte(string(stat), ')')
	return i < 0 || !strings.HasPrefix(string(stat[i+1:]), " Z")
}

// closedPort is a port of this machine nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestReadyHTTPMarksReadyAndStopsProbing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable) // "listening" is not yet "serving"
		}
	}))
	defer srv.Close()
	var seen atomic.Pointer[model.Status]
	// The output never matches ready_on: with both set, either makes the job ready.
	st, log, _ := run(t, Spec{Shell: testShell, Cmd: "echo booting; sleep 2.5", ReadyOn: "never printed", ReadyHTTP: srv.URL + "/health"}, whenReady(&seen))
	s := seen.Load()
	if s == nil || s.ReadyBy != model.ByReadyHTTP || s.ReadyAt == nil {
		t.Fatalf("while running: %+v", s)
	}
	if st.State != model.Succeeded || st.ReadyBy != model.ByReadyHTTP || st.ReadyAt == nil {
		t.Fatalf("final: %+v", st)
	}
	if n := hits.Load(); n != 3 {
		t.Fatalf("%d requests: the probe did not stop at the first good answer", n)
	}
	if !strings.Contains(log, "] ready: ready_http answered ("+srv.URL+"/health)") || strings.Contains(log, "never ready") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestReadyTCPWaitsForTheListener(t *testing.T) {
	addr := closedPort(t)
	var seen atomic.Pointer[model.Status]
	var early atomic.Bool
	st, _, _ := run(t, Spec{Shell: testShell, Cmd: "sleep 2.5", ReadyTCP: addr}, func(p store.Paths) {
		time.Sleep(600 * time.Millisecond)
		if s, ok, _ := p.ReadStatus("j"); ok && s.State == model.Ready {
			early.Store(true)
		}
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		defer l.Close()
		whenReady(&seen)(p)
	})
	if early.Load() {
		t.Fatal("ready before anything listened")
	}
	if s := seen.Load(); s == nil || s.ReadyBy != model.ByReadyTCP || st.State != model.Succeeded || st.ReadyBy != model.ByReadyTCP {
		t.Fatalf("while running: %+v, final: %+v", s, st)
	}
}

func TestReadyCmdRunsLikeTheJob(t *testing.T) {
	cwd := t.TempDir()
	var seen atomic.Pointer[model.Status]
	// The probe sees the job's directory and environment, and a failing pipeline is a failure as in the job.
	st, log, _ := run(t, Spec{Shell: testShell, Cmd: "sleep 0.6; touch up; sleep 2", Cwd: cwd, Env: map[string]string{"PROBE_WANTS": "up"},
		ReadyCmd: `echo probe-$((1+1))-output; test -f "$PROBE_WANTS" | cat`}, whenReady(&seen))
	s := seen.Load()
	if s == nil || s.ReadyBy != model.ByReadyCmd || st.State != model.Succeeded || st.ReadyBy != model.ByReadyCmd {
		t.Fatalf("while running: %+v, final: %+v", s, st)
	}
	if s.ReadyAt.Sub(s.StartedAt) < 500*time.Millisecond {
		t.Fatalf("ready after %s, before the file was there", s.ReadyAt.Sub(s.StartedAt))
	}
	if strings.Contains(log, "probe-2-output") {
		t.Fatalf("the probe's output is in the job's log:\n%s", log)
	}
}

func TestReadyOnFirstStopsTheProbes(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	var seen atomic.Pointer[model.Status]
	var atReady atomic.Int32
	st, log, _ := run(t, Spec{Shell: testShell, Cmd: "echo listening; sleep 2.5", ReadyOn: "listening", ReadyHTTP: srv.URL}, func(p store.Paths) {
		whenReady(&seen)(p)
		time.Sleep(300 * time.Millisecond) // an attempt under way when the job became ready may still land
		atReady.Store(hits.Load())
	})
	if s := seen.Load(); s == nil || s.ReadyBy != model.ByReadyOn || st.ReadyBy != model.ByReadyOn {
		t.Fatalf("while running: %+v, final: %+v", s, st)
	}
	if hits.Load() != atReady.Load() {
		t.Fatalf("the probe went on after ready_on matched: %d requests then, %d at the end", atReady.Load(), hits.Load())
	}
	if strings.Contains(log, "never ready") {
		t.Fatalf("log:\n%s", log)
	}
}

// A probe that never passes must not keep a finished job alive, nor leave its own command behind.
func TestNeverReadyProbeDoesNotOutliveTheJob(t *testing.T) {
	cwd := t.TempDir()
	st, log, d := run(t, Spec{Shell: testShell, Cmd: "sleep 0.8; echo done", Cwd: cwd, ReadyTCP: closedPort(t),
		ReadyCmd: selfPid + " > probe.pid; sleep 60 & " + lastPid + " > child.pid; wait"}, nil)
	if st.State != model.Succeeded || st.ReadyAt != nil || st.ReadyBy != "" {
		t.Fatalf("%+v", st)
	}
	if d > 5*time.Second {
		t.Fatalf("the job took %s: the probe held it", d)
	}
	for _, f := range []string{"probe.pid", "child.pid"} {
		raw, err := os.ReadFile(filepath.Join(cwd, f))
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			t.Fatalf("%s: %q %v (the probe command did not run)", f, raw, err)
		}
		for i := 0; running(pid) && i < 50; i++ {
			time.Sleep(20 * time.Millisecond)
		}
		if running(pid) {
			t.Errorf("the probe's process %d (%s) outlived the job", pid, f)
		}
	}
	// The reason is the system's own words: "connection refused", and a longer sentence on Windows.
	why := "was never ready: connection refused"
	if runtime.GOOS == "windows" {
		why = "was never ready: No connection could be made"
	}
	if !strings.Contains(log, "ready_tcp (") || !strings.Contains(log, why) {
		t.Fatalf("log does not say why it was never ready:\n%s", log)
	}
}

func TestNeverReadyJobStillEndsAtItsTimeout(t *testing.T) {
	st, _, d := run(t, Spec{Shell: testShell, Cmd: "sleep 60", TimeoutSec: 1, ReadyTCP: closedPort(t), ReadyCmd: "sleep 60"}, nil)
	if st.State != model.TimedOut || st.ReadyAt != nil || d > 6*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
}

func TestNeverReadyJobIsStillIdleKilled(t *testing.T) {
	st, _, d := run(t, Spec{Shell: testShell, Cmd: "sleep 60", IdleTimeoutSec: 1, ReadyCmd: "false"}, nil)
	if st.State != model.IdleKilled || d > 6*time.Second {
		t.Fatalf("%+v after %s", st, d)
	}
}

func TestReadyCmdAttemptEndsWithItsContext(t *testing.T) {
	cwd := t.TempDir()
	c := cmdProbe(Spec{Shell: testShell, Cwd: cwd, ReadyCmd: selfPid + " > pid; " + execSleep})
	// The deadline must come after the shell has written its pid, and how long a shell takes to start is not known:
	// Git for Windows' sh has taken over a second on a busy machine. So an attempt that ended before the pid was
	// written says nothing and is repeated with twice the time.
	for limit := 300 * time.Millisecond; ; limit *= 2 {
		_ = os.Remove(filepath.Join(cwd, "pid"))
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		began := time.Now()
		err := c.Try(ctx)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "still running") || time.Since(began) > limit+3*time.Second {
			t.Fatalf("%v after %s (limit %s)", err, time.Since(began), limit)
		}
		raw, _ := os.ReadFile(filepath.Join(cwd, "pid"))
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		if pid <= 0 && limit < 10*time.Second {
			continue
		}
		if pid <= 0 || running(pid) {
			t.Fatalf("the attempt's process %q is still there (limit %s)", raw, limit)
		}
		break
	}
	if err := cmdProbe(Spec{Shell: testShell, Cwd: cwd, ReadyCmd: "exit 3"}).Try(context.Background()); err == nil || err.Error() != "exit 3" {
		t.Fatalf("%v", err)
	}
}

func TestBadProbeFailsTheJobBeforeItRuns(t *testing.T) {
	for _, spec := range []Spec{
		{Cmd: "touch ran", ReadyHTTP: "http://example.com/"}, // the daemon refuses these at submit; so does the supervisor
		{Cmd: "touch ran", ReadyTCP: "10.0.0.1:22"},
		{Cmd: "touch ran", ReadyHTTP: "http://example.com/", ReadyHosts: []string{"example.org"}},
	} {
		p := store.Paths{Root: t.TempDir()}
		if err := p.Ensure(); err != nil {
			t.Fatal(err)
		}
		spec.Cwd, spec.TimeoutSec = t.TempDir(), 30
		if err := store.WriteJSON(p.Spec("j"), spec); err != nil {
			t.Fatal(err)
		}
		err := Run(p, "j", fast())
		st, _, _ := p.ReadStatus("j")
		if err == nil || !strings.Contains(err.Error(), "only reach this machine") || st.State != model.Failed {
			t.Fatalf("%v %+v", err, st)
		}
		if _, serr := os.Stat(filepath.Join(spec.Cwd, "ran")); serr == nil {
			t.Fatal("the command ran")
		}
	}
}
