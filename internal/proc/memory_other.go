//go:build !windows && !linux && !darwin

package proc

// TreeMemoryMB is not measured on this OS.
func TreeMemoryMB(pid int) int { return 0 }

// FreeMemoryMB is not measured on this OS.
func FreeMemoryMB() int { return 0 }
