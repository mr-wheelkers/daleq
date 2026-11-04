//go:build windows

package proc

import (
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const (
	createNewProcessGroup = 0x00000200
	detachedProcess       = 0x00000008
	createNoWindow        = 0x08000000
)

// Shell returns the command that runs cmd through cmd.exe.
func Shell(cmd string) *exec.Cmd {
	c := exec.Command("cmd.exe")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: "/S /C \"" + cmd + "\""}
	return c
}

// NewGroup puts c in its own process group. Tree kills go through taskkill /T.
// TODO: assign to a Job Object with KILL_ON_JOB_CLOSE so grandchildren cannot escape.
func NewGroup(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CreationFlags |= createNewProcessGroup | createNoWindow
}

// Detach starts c without a console, outliving the daemon.
func Detach(c *exec.Cmd) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.CreationFlags |= detachedProcess | createNewProcessGroup
}

func taskkill(pid int, force bool) {
	args := []string{"/T", "/PID", strconv.Itoa(pid)}
	if force {
		args = append([]string{"/F"}, args...)
	}
	_ = exec.Command("taskkill", args...).Run()
}

// Terminate stops the tree rooted at pid. Console programs ignore a polite taskkill, so it is forced.
func Terminate(pid int) { taskkill(pid, true) }

// Kill force-kills the tree rooted at pid.
func Kill(pid int) { taskkill(pid, true) }

// GroupAlive reports whether the root of the tree is still there (Windows has no cheap group probe).
func GroupAlive(pid int) bool { return Alive(pid) }

// Alive reports whether process pid exists.
func Alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(syscall.PROCESS_QUERY_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}

// Signal is a no-op on Windows: the supervisor polls its cancel file, and killing it would orphan the command.
func Signal(pid int) {}

// StartTime is not implemented on Windows; callers then never kill by a recorded pid.
func StartTime(pid int) (time.Time, bool) { return time.Time{}, false }
