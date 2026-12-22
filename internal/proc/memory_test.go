package proc

import (
	"runtime"
	"testing"
)

func TestGroupRSSSumsOneProcessGroup(t *testing.T) {
	out := "  100   2048\n  100  1024\n  200 999999\n garbage\n"
	if got := groupRSSMB(out, 100); got != 3 {
		t.Fatalf("got %d MiB, want 3", got)
	}
	if got := groupRSSMB("  7   944\n", 7); got != 1 {
		t.Fatalf("a group of 944 KiB has %d MiB, want 1: 0 means unknown", got)
	}
	if got := groupRSSMB(out, 300); got != 0 {
		t.Fatalf("an absent group has %d MiB", got)
	}
}

// Every OS daleq ships for can say how much memory is free: the scheduler holds jobs back on it.
func TestFreeMemoryIsKnownHere(t *testing.T) {
	switch runtime.GOOS {
	case "windows", "linux", "darwin":
	default:
		t.Skip("not measured on " + runtime.GOOS)
	}
	if mb := FreeMemoryMB(); mb <= 0 {
		t.Fatalf("free memory: %d MiB", mb)
	}
}

func TestVMStatFreeCountsWhatCanBeHandedOut(t *testing.T) {
	out := `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               10000.
Pages active:                            300000.
Pages inactive:                           20000.
Pages speculative:                         2000.
Pages wired down:                        150000.
Pages purgeable:                           1000.
"Translation faults":                 123456789.
`
	// 33000 pages of 16 KiB
	if got, want := vmStatFreeMB(out), 33000*16384>>20; got != want {
		t.Fatalf("got %d MiB, want %d", got, want)
	}
	if got := vmStatFreeMB("nonsense"); got != 0 {
		t.Fatalf("nonsense gives %d", got)
	}
}
