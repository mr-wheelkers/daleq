package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// stopCmd stops this home's daemon, so that the next call starts one on the current binary (after an update).
// Running jobs are not touched: they live under their own supervisors.
func stopCmd(paths store.Paths, args []string, stdout io.Writer) (int, error) {
	if len(args) > 0 {
		return 64, usageError{"usage: daleq stop"}
	}
	pid, err := stopDaemon(paths, 10*time.Second)
	switch {
	case err != nil:
		return 4, err
	case pid == 0:
		fmt.Fprintf(stdout, "no daleq daemon is running for %s\n", paths.Root)
	default:
		fmt.Fprintf(stdout, "stopped the daleq daemon (pid %d); running jobs keep going\n", pid)
	}
	return 0, nil
}

// stopDaemon stops the daemon of paths and waits up to grace for it to go; it returns the pid it stopped, or 0
// when none was running. It never signals a process it cannot tie to the daemon: a pid in daemon.pid alone could
// be anything after a crash or a reboot. The pid comes from the daemon itself, over the (checked) socket; from an
// older daemon that does not say, from daemon.pid, but only while a daemon holds the daemon lock and only if that
// process is older than the file it wrote.
func stopDaemon(paths store.Paths, grace time.Duration) (int, error) {
	return stopDaemonExcept(paths, grace, 0)
}

// handOver stops a daemon started on demand so that the service, whose process is servicePID, takes over; it
// leaves the service's own daemon alone. On macOS this matters beyond tidiness: a daemon started from an app's
// process (a terminal, a Claude Code session) is that app's for Local Network access, and loses the local network
// (connect: no route to host) when that process ends. Started by launchd, it is nobody's but its own.
func handOver(paths store.Paths, servicePID int) (int, error) {
	return stopDaemonExcept(paths, 10*time.Second, servicePID)
}

// stopDaemonExcept is stopDaemon, but it stops nothing when the daemon is process except (0: no exception).
func stopDaemonExcept(paths store.Paths, grace time.Duration, except int) (int, error) {
	if !proc.LockHeld(paths.DaemonLock()) {
		return 0, nil
	}
	pid := 0
	res, err := client.Client{Paths: paths}.Call(server.Request{Op: server.OpPing})
	if err == nil {
		pid = res.Pid
	}
	if pid == 0 {
		if pid, err = pidFromFile(paths); err != nil {
			return 0, fmt.Errorf("a daemon holds %s but its pid is unknown (%v); stop it yourself", paths.DaemonLock(), err)
		}
	}
	if except != 0 && pid == except {
		return 0, nil
	}
	if pid == os.Getpid() {
		return 0, fmt.Errorf("refusing to stop pid %d: that is this process", pid)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return 0, err
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		if err := p.Kill(); err != nil { // Windows has no SIGTERM
			return 0, fmt.Errorf("stopping pid %d: %w", pid, err)
		}
	}
	for deadline := time.Now().Add(grace); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if !proc.LockHeld(paths.DaemonLock()) {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("the daemon (pid %d) is still running after %s", pid, grace)
}

func pidFromFile(paths store.Paths) (int, error) {
	fi, err := os.Stat(paths.PIDFile())
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(paths.PIDFile())
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("%s holds no pid", paths.PIDFile())
	}
	start, ok := proc.StartTime(pid)
	if !ok {
		return 0, fmt.Errorf("pid %d from %s is not running", pid, paths.PIDFile())
	}
	if start.After(fi.ModTime().Add(2 * time.Second)) {
		return 0, fmt.Errorf("pid %d started after %s was written, so it is another process", pid, paths.PIDFile())
	}
	return pid, nil
}
