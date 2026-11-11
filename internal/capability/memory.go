package capability

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// MemoryMB is the machine's physical memory in MiB, or 0 when unknown (memory is then not accounted on it).
func MemoryMB() int {
	switch runtime.GOOS {
	case "darwin", "freebsd":
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "sysctl", "-n", "hw.memsize").Output() // darwin only (and freebsd)
		if err != nil {
			out, err = exec.CommandContext(ctx, "sysctl", "-n", "hw.physmem").Output() // darwin only (and freebsd)
		}
		if err == nil {
			if b, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil {
				return int(b >> 20)
			}
		}
	case "linux":
		f, err := os.Open("/proc/meminfo")
		if err != nil {
			return 0
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) >= 2 && fields[0] == "MemTotal:" {
				if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					return int(kb >> 10)
				}
			}
		}
	case "windows":
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := proc.Hidden(exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
			"(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory")).Output()
		if err == nil {
			if b, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil {
				return int(b >> 20)
			}
		}
	}
	return 0
}
