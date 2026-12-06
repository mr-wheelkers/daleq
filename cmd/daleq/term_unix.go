//go:build !windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

type winsize struct{ Row, Col, X, Y uint16 }

func termSize(f *os.File) (winsize, bool) {
	var ws winsize
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	return ws, errno == 0
}

func isTerminal(f *os.File) bool {
	_, ok := termSize(f)
	return ok
}

func termWidth(f *os.File) int {
	ws, ok := termSize(f)
	if !ok {
		return 0
	}
	return int(ws.Col)
}

// isConsole says whether f is a terminal someone can type an answer into.
func isConsole(f *os.File) bool { return isTerminal(f) }
