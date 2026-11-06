//go:build !windows

// Package proc hides the per-OS parts of running commands: process groups, killing a whole tree, detaching.
package proc

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Shell returns the command that runs cmd through the platform shell.
func Shell(cmd string) *exec.Cmd { return exec.Command("/bin/sh", "-c", cmd) }

// ShellPipefail runs cmd with pipefail on, so `make test | tail -30` fails when make fails instead of taking
// tail's status. It uses /bin/sh when that supports pipefail (macOS, bash, zsh, dash 0.5.11+, busybox ash), else
// bash (Debian and Ubuntu's dash has no pipefail), else plain Shell.
func ShellPipefail(cmd string) *exec.Cmd {
	sh := PipefailShell()
	if sh == "" {
		return Shell(cmd)
	}
	return exec.Command(sh, "-o", "pipefail", "-c", cmd)
}

// PipefailShell is the shell ShellPipefail uses, or "" when none here supports pipefail. Probed once.
var PipefailShell = sync.OnceValue(func() string {
	candidates := []string{"/bin/sh", "/bin/bash", "/usr/bin/bash", "/usr/local/bin/bash"}
	if p, err := exec.LookPath("bash"); err == nil {
		candidates = append(candidates, p)
	}
	for _, sh := range candidates {
		if pipefailWorks(sh) {
			return sh
		}
	}
	return ""
})

// pipefailWorks reports whether sh takes -o pipefail: a shell without the option rejects it, so true|true fails too.
func pipefailWorks(sh string) bool {
	code := func(script string) int {
		err := exec.Command(sh, "-o", "pipefail", "-c", script).Run()
		var ee *exec.ExitError
		switch {
		case err == nil:
			return 0
		case errors.As(err, &ee):
			return ee.ExitCode()
		}
		return -1
	}
	return code("true | true") == 0 && code("false | true") == 1
}

// NewGroup makes c the leader of a new process group, so the whole tree can be signalled at once.
func NewGroup(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.Setpgid = true
}

// Started must be called right after c.Start for a command prepared with NewGroup. On Windows it puts the
// (suspended) process in its Job Object and resumes it; here the process group already exists, so it does nothing.
func Started(c *exec.Cmd) error { return nil }

// Detach starts c in a new session: it outlives the daemon that started it and gets no terminal signals.
func Detach(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.Setsid = true
}

// Terminate asks the group led by pid to stop (SIGTERM).
func Terminate(pid int) { _ = syscall.Kill(-pid, syscall.SIGTERM) }

// Kill kills the group led by pid (SIGKILL).
func Kill(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }

// GroupAlive reports whether any process of the group led by pid is left.
func GroupAlive(pid int) bool {
	err := syscall.Kill(-pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Alive reports whether process pid exists.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Signal sends SIGTERM to a single process (the supervisor).
func Signal(pid int) { _ = syscall.Kill(pid, syscall.SIGTERM) }

// StartTime returns when process pid started, from ps (elapsed time), or false if it cannot tell.
func StartTime(pid int) (time.Time, bool) {
	out, err := exec.Command("ps", "-o", "etime=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return time.Time{}, false
	}
	return parseEtime(strings.TrimSpace(string(out)))
}

// parseEtime reads ps's [[dd-]hh:]mm:ss.
func parseEtime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	days := 0
	if d, rest, ok := strings.Cut(s, "-"); ok {
		n, err := strconv.Atoi(d)
		if err != nil {
			return time.Time{}, false
		}
		days, s = n, rest
	}
	parts := strings.Split(s, ":")
	secs := 0
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return time.Time{}, false
		}
		secs = secs*60 + n
	}
	return time.Now().Add(-time.Duration(days*86400+secs) * time.Second), true
}
