package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// Windows: a terminal check without extra dependencies is the character-device mode; width is not probed, so
// lines are not cut (Windows Terminal handles ANSI sequences).
func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func termWidth(*os.File) int { return 0 }

// isConsole says whether f is a console someone can type an answer into. The character-device mode is not enough
// for that: the null device (stdin of a background process, `< NUL`) is one too.
func isConsole(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}
