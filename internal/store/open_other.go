//go:build !windows

package store

import "os"

// See open_windows.go for why Windows needs more than the plain calls.

// openRead opens a log file for reading.
func openRead(path string) (*os.File, error) { return os.Open(path) }

// readFile reads a file that other processes replace by rename.
func readFile(path string) ([]byte, error) { return os.ReadFile(path) }

// renameOver replaces to with from.
func renameOver(from, to string) error { return os.Rename(from, to) }

// removeSegment drops a rotated segment; readers that have it open keep reading it. False = still there.
func removeSegment(path string) bool { return os.Remove(path) == nil }
