//go:build darwin

package proc

import (
	"os/exec"
	"strings"
	"testing"
)

// A command started with application policy still runs with its own arguments, directory and environment, and
// its exit code comes back.
func TestAppPolicyRunsTheSameCommand(t *testing.T) {
	c := exec.Command("/bin/sh", "-c", `printf '%s %s' "$PWD" "$DALEQ_T"; exit 3`)
	c.Dir = "/usr"
	c.Env = []string{"DALEQ_T=x y", "PATH=/usr/bin:/bin"}
	c = AppPolicy(c)
	if c.Path != taskpolicy {
		t.Fatalf("starts %s, want %s", c.Path, taskpolicy)
	}
	out, err := c.Output()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 3 {
		t.Fatalf("exit: %v, output %q", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "/usr x y" {
		t.Fatalf("output %q", got)
	}
}

// A command that cannot be found keeps its own error instead of becoming a taskpolicy call.
func TestAppPolicyLeavesAMissingCommandAlone(t *testing.T) {
	c := exec.Command("daleq-no-such-program")
	if got := AppPolicy(c); got != c {
		t.Fatalf("wrapped a command that cannot start: %v", got.Args)
	}
}
