//go:build !windows

package main

import (
	"os"
	"syscall"
)

// startAgain replaces this process with the binary at exe, with the same arguments: the same process id, so a
// service manager (systemd, launchd) sees its service go on. It returns only when that failed.
func startAgain(exe string, args []string) error {
	return syscall.Exec(exe, args, os.Environ())
}
