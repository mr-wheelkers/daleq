package proc

import (
	"errors"
	"os/exec"
	"testing"
)

func exitOf(t *testing.T, c *exec.Cmd, err error) int {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var ee *exec.ExitError
	switch err := c.Run(); {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	default:
		t.Fatal(err)
		return -1
	}
}

// A job that names sh or bash gets pipefail like one that names no shell: `make test | tail -30` fails when make
// does. On Windows these are the only shells with pipefail (Git for Windows' bash and sh).
func TestNamedShellsRunWithPipefail(t *testing.T) {
	for _, name := range []string{"bash", "sh"} {
		bin := Resolve(name)
		if bin == "" {
			t.Logf("no %s here", name)
			continue
		}
		if !pipefailWorks(bin) { // Debian and Ubuntu's sh (dash before 0.5.11) has no pipefail
			c, err := ShellNamed(name, "false | true", true)
			if got := exitOf(t, c, err); got != 0 {
				t.Errorf("%s without pipefail: false | true exited %d, want 0 (plain %s)", name, got, name)
			}
			continue
		}
		c, err := ShellNamed(name, "false | true", true)
		if got := exitOf(t, c, err); got != 1 {
			t.Errorf("%s: false | true exited %d, want 1", name, got)
		}
		c, err = ShellNamed(name, "echo a | cat", true)
		if got := exitOf(t, c, err); got != 0 {
			t.Errorf("%s: echo a | cat exited %d, want 0", name, got)
		}
		// pipefail off (--no-pipefail, DALEQ_PIPEFAIL=0): the status of the last command, as plain sh gives.
		c, err = ShellNamed(name, "false | true", false)
		if got := exitOf(t, c, err); got != 0 {
			t.Errorf("%s, pipefail off: false | true exited %d, want 0", name, got)
		}
	}
}
