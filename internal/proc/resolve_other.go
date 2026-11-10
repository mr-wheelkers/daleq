//go:build !windows

package proc

import "os/exec"

// Resolve finds the executable a job means by a tool name: on unix, simply the one on PATH ("" if none). See
// resolve_windows.go for why Windows is different.
func Resolve(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}
