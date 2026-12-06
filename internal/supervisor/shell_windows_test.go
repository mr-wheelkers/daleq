//go:build windows

package supervisor

// testShell is the shell of the tests whose commands are written for sh: Git for Windows' sh, as --shell sh gives.
// The tests of what cmd.exe does (supervisor_windows_test.go) name no shell.
const testShell = "sh"

// How a test's command writes down a process id that running() can look up. Git for Windows' sh counts its own
// process ids ($$, $!), which are not Windows'; /proc/PID/winpid has the Windows one. And exec there starts a new
// Windows process, so the shell stays to be the one that is looked up.
const (
	selfPid   = "cat /proc/$$/winpid"
	lastPid   = "cat /proc/$!/winpid"
	execSleep = "sleep 60"
)
