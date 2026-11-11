//go:build !windows

package proc

import "os/exec"

// Hidden returns c unchanged: only Windows opens console windows for child processes (see hide_windows.go).
func Hidden(c *exec.Cmd) *exec.Cmd { return c }
