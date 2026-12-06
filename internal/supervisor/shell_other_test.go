//go:build !windows

package supervisor

// testShell is the shell of the tests whose commands are written for sh: here the default one.
const testShell = ""

// How a test's command writes down a process id that running() can look up (see shell_windows_test.go).
const (
	selfPid   = "echo $$"
	lastPid   = "echo $!"
	execSleep = "exec sleep 60"
)
