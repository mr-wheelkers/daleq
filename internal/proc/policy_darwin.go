//go:build darwin

package proc

import (
	"os"
	"os/exec"
)

// taskpolicy is macOS's tool for starting a program under another scheduling policy.
const taskpolicy = "/usr/sbin/taskpolicy"

// AppPolicy returns c changed to start with the policy of an application rather than the one it would inherit.
// A daemon installed as a launchd agent with ProcessType Background passes that on to what it starts: low
// priority, efficiency cores only on Apple silicon, late timers. A build or a test run there takes several times
// longer. c must not have been started; without taskpolicy it is returned unchanged.
func AppPolicy(c *exec.Cmd) *exec.Cmd {
	if c.Err != nil || len(c.Args) == 0 {
		return c
	}
	if _, err := os.Stat(taskpolicy); err != nil {
		return c
	}
	n := exec.Command(taskpolicy, append([]string{"-a", c.Path}, c.Args[1:]...)...)
	n.Dir, n.Env, n.SysProcAttr = c.Dir, c.Env, c.SysProcAttr
	n.Stdin, n.Stdout, n.Stderr = c.Stdin, c.Stdout, c.Stderr
	return n
}
