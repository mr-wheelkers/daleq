package proc

import (
	"strconv"
	"strings"
)

// groupRSSMB sums the resident memory of the process group pgid in the output of `ps -axo pgid=,rss=` (rss in
// KiB), in MiB.
func groupRSSMB(out string, pgid int) int {
	want := strconv.Itoa(pgid)
	kb := int64(0)
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || f[0] != want {
			continue
		}
		if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
			kb += n
		}
	}
	return int((kb + 1<<10 - 1) >> 10) // rounded up: 0 means unknown, not small
}

// vmStatFreeMB reads vm_stat's output: "Mach Virtual Memory Statistics: (page size of 16384 bytes)" and lines
// such as "Pages free:    12345.".
func vmStatFreeMB(out string) int {
	page := int64(4096)
	if i := strings.Index(out, "page size of "); i >= 0 {
		f := strings.Fields(out[i+len("page size of "):])
		if len(f) > 0 {
			if n, err := strconv.ParseInt(f[0], 10, 64); err == nil && n > 0 {
				page = n
			}
		}
	}
	pages := int64(0)
	for _, line := range strings.Split(out, "\n") {
		name, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(name) {
		case "Pages free", "Pages inactive", "Pages speculative", "Pages purgeable":
			if n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(val), "."), 10, 64); err == nil {
				pages += n
			}
		}
	}
	return int(pages * page >> 20)
}
