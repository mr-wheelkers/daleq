//go:build windows

package main

import (
	"os"
	"os/exec"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// startAgain starts the binary at exe with the same arguments, detached, and returns for this process to exit:
// Windows cannot replace a running process's program.
func startAgain(exe string, args []string) error {
	cmd := exec.Command(exe, args[1:]...)         // detached below: no console, so no window
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr // the daemon's log, when this one writes to it
	proc.Detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
