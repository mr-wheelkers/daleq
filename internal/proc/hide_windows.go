//go:build windows

package proc

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// Hidden makes c start without a console window of its own, and returns it.
//
// daleq's daemon and supervisors run detached, with no console. On Windows, a console program started from such a
// process without CREATE_NO_WINDOW gets a new, visible console window (a whole Windows Terminal window when that is
// the default terminal). The daemon's capability probe alone starts about a dozen (git, go, node, java, docker,
// powershell, bash, gh, …), and with many daemons starting at once those windows used up the machine's memory.
// Every helper process daleq starts itself goes through Hidden. Job commands are hidden by NewGroup instead.
func Hidden(c *exec.Cmd) *exec.Cmd {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.HideWindow = true
	if c.SysProcAttr.CreationFlags&windows.DETACHED_PROCESS == 0 {
		c.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	}
	return c
}
