package main

import "os"

// Windows: a terminal check without extra dependencies is the character-device mode; width is not probed, so
// lines are not cut (Windows Terminal handles ANSI sequences).
func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func termWidth(*os.File) int { return 0 }
