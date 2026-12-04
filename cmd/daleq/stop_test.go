package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// The test binary doubles as a stand-in daemon: holds the daemon lock of DALEQ_TEST_LOCK until killed.
func init() {
	if lock := os.Getenv("DALEQ_TEST_LOCK"); lock != "" {
		if _, err := proc.HoldLock(lock); err != nil {
			os.Exit(3)
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

// fakeDaemon starts a process holding paths' daemon lock (when lock is set) or just sleeping.
func fakeDaemon(t *testing.T, paths store.Paths, lock bool) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if lock {
		cmd.Env = append(os.Environ(), "DALEQ_TEST_LOCK="+paths.DaemonLock())
	} else {
		cmd.Env = append(os.Environ(), "DALEQ_TEST_LOCK="+filepath.Join(t.TempDir(), "other.lock"))
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for i := 0; lock && i < 200 && !proc.LockHeld(paths.DaemonLock()); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	return cmd
}

func writePID(t *testing.T, paths store.Paths, pid int, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(paths.PIDFile(), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(paths.PIDFile(), at, at); err != nil {
		t.Fatal(err)
	}
}

// A daemon.pid left by a crash or before a reboot names whatever process got that pid since. With no daemon
// holding the lock, stop must not signal it.
func TestStopIgnoresStalePIDFile(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	paths := store.Paths{Root: t.TempDir()}
	bystander := fakeDaemon(t, paths, false)
	writePID(t, paths, bystander.Process.Pid, 0)
	if pid, err := stopDaemon(paths, time.Second); pid != 0 || err != nil {
		t.Fatalf("stopped %d, %v", pid, err)
	}
	if !proc.Alive(bystander.Process.Pid) {
		t.Fatal("an unrelated process was killed")
	}
}

// A daemon holds the lock, but daemon.pid predates the process it names: that pid was reused, so refuse.
func TestStopRefusesReusedPID(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	paths := store.Paths{Root: t.TempDir()}
	fakeDaemon(t, paths, true)
	bystander := fakeDaemon(t, store.Paths{Root: t.TempDir()}, false)
	writePID(t, paths, bystander.Process.Pid, time.Hour)
	if pid, err := stopDaemon(paths, time.Second); pid != 0 || err == nil {
		t.Fatalf("stopped %d, %v", pid, err)
	}
	if !proc.Alive(bystander.Process.Pid) {
		t.Fatal("an unrelated process was killed")
	}
}

// An older daemon that does not report its pid over the socket is stopped through daemon.pid, which it wrote.
func TestStopDaemonFromPIDFile(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	paths := store.Paths{Root: t.TempDir()}
	d := fakeDaemon(t, paths, true)
	writePID(t, paths, d.Process.Pid, 0)
	pid, err := stopDaemon(paths, 5*time.Second)
	if err != nil || pid != d.Process.Pid {
		t.Fatalf("stopped %d, %v", pid, err)
	}
	if proc.LockHeld(paths.DaemonLock()) {
		t.Fatal("the daemon still holds its lock")
	}
}

// daleq service install on macOS stops a daemon started on demand, so the launchd agent takes over: a daemon
// started from an app's process (a terminal, a Claude Code session) loses the local network when that process
// ends, because macOS grants Local Network access to the app responsible for it.
func TestServiceHandOverStopsTheOnDemandDaemon(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	paths := store.Paths{Root: t.TempDir()}
	d := fakeDaemon(t, paths, true)
	writePID(t, paths, d.Process.Pid, 0)
	pid, err := handOver(paths, d.Process.Pid+100000)
	if err != nil || pid != d.Process.Pid {
		t.Fatalf("handed over from %d, %v", pid, err)
	}
	if proc.LockHeld(paths.DaemonLock()) {
		t.Fatal("the on-demand daemon still holds its lock")
	}
}

// The service's own daemon is left alone: it is the one that should run.
func TestServiceHandOverKeepsTheServiceDaemon(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	paths := store.Paths{Root: t.TempDir()}
	d := fakeDaemon(t, paths, true)
	writePID(t, paths, d.Process.Pid, 0)
	if pid, err := handOver(paths, d.Process.Pid); pid != 0 || err != nil {
		t.Fatalf("handed over from %d, %v", pid, err)
	}
	if !proc.LockHeld(paths.DaemonLock()) {
		t.Fatal("the service's daemon was stopped")
	}
}

// With no daemon running there is nothing to hand over.
func TestServiceHandOverWithoutADaemon(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	paths := store.Paths{Root: t.TempDir()}
	if pid, err := handOver(paths, 0); pid != 0 || err != nil {
		t.Fatalf("handed over from %d, %v", pid, err)
	}
}
