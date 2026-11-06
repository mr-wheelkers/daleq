//go:build !windows

package proc

import (
	"errors"
	"os/exec"
	"testing"
)

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

func TestShellPipefail(t *testing.T) {
	if got := exitCode(Shell("false | true").Run()); got != 0 {
		t.Fatalf("plain sh: false | true exited %d, want 0", got)
	}
	if !pipefailOK() {
		t.Skip("/bin/sh has no pipefail")
	}
	if got := exitCode(ShellPipefail("false | true").Run()); got != 1 {
		t.Fatalf("pipefail: false | true exited %d, want 1", got)
	}
	if got := exitCode(ShellPipefail("echo a | cat").Run()); got != 0 {
		t.Fatalf("pipefail: echo a | cat exited %d, want 0", got)
	}
}
