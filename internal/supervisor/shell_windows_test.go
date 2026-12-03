//go:build windows

package supervisor

// testShell is the shell of the tests whose commands are written for sh: Git for Windows' sh, as --shell sh gives.
// The tests of what cmd.exe does (supervisor_windows_test.go) name no shell.
const testShell = "sh"
