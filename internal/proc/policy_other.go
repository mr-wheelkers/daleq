//go:build !darwin

package proc

import "os/exec"

// AppPolicy returns c unchanged: only macOS passes a background policy on to what a service starts (see
// policy_darwin.go).
func AppPolicy(c *exec.Cmd) *exec.Cmd { return c }
