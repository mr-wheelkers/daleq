//go:build darwin

package proc

import (
	"context"
	"os/exec"
	"time"
)

// TreeMemoryMB is the memory the process group led by pid holds now (resident), in MiB; 0 when unknown. The
// caller keeps the largest value it saw: a spike between two calls is missed.
func TreeMemoryMB(pid int) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-axo", "pgid=,rss=").Output()
	if err != nil {
		return 0
	}
	return groupRSSMB(string(out), pid)
}

// FreeMemoryMB is the memory this machine can hand out without pushing others out (free, inactive, speculative
// and purgeable pages of vm_stat), in MiB; 0 when unknown.
func FreeMemoryMB() int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/vm_stat").Output()
	if err != nil {
		return 0
	}
	return vmStatFreeMB(string(out))
}
