//go:build linux

package proc

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// TreeMemoryMB is the memory the process group led by pid holds now (resident), in MiB; 0 when unknown. The
// caller keeps the largest value it saw: a spike between two calls is missed.
func TreeMemoryMB(pid int) int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	want := strconv.Itoa(pid)
	pages := int64(0)
	for _, e := range entries {
		if n := e.Name(); n[0] < '0' || n[0] > '9' {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (comm) state ppid pgrp … rss is the 24th field; comm may hold spaces and brackets.
		s := string(b)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 22 || f[2] != want {
			continue
		}
		if rss, err := strconv.ParseInt(f[21], 10, 64); err == nil {
			pages += rss
		}
	}
	return int((pages*int64(os.Getpagesize()) + 1<<20 - 1) >> 20) // rounded up: 0 means unknown, not small
}

// FreeMemoryMB is the memory this machine can still hand out without swapping (MemAvailable), in MiB; 0 when
// unknown.
func FreeMemoryMB() int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "MemAvailable:" {
			if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				return int(kb >> 10)
			}
		}
	}
	return 0
}
