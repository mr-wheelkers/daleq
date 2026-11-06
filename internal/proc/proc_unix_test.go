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
	if PipefailShell() == "" {
		t.Skip("no shell here supports pipefail (neither /bin/sh nor bash)")
	}
	if got := exitCode(ShellPipefail("false | true").Run()); got != 1 {
		t.Fatalf("pipefail: false | true exited %d, want 1", got)
	}
	if got := exitCode(ShellPipefail("echo a | cat").Run()); got != 0 {
		t.Fatalf("pipefail: echo a | cat exited %d, want 0", got)
	}
}

// Where bash exists, pipefail must be on: Debian and Ubuntu's /bin/sh (dash) lacks it, and bash takes over.
func TestPipefailFallsBackToBash(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	if !pipefailWorks(bash) {
		t.Fatalf("%s should take -o pipefail", bash)
	}
	if PipefailShell() == "" {
		t.Fatal("bash is here, so ShellPipefail must have a shell")
	}
}
