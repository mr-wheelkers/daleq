//go:build !windows

// Package proc hides the per-OS parts of running commands: process groups, killing a whole tree, detaching.
package proc

import (
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Shell returns the command that runs cmd through the platform shell.
func Shell(cmd string) *exec.Cmd { return exec.Command("/bin/sh", "-c", cmd) }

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
