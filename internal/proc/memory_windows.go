//go:build windows

package proc

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")

// TreeMemoryMB is the most memory the command tree led by pid has held at once so far (committed, as its Job
// Object counted it), in MiB; 0 when unknown. Windows keeps the peak itself, so a spike between two calls is
// not missed.
func TreeMemoryMB(pid int) int {
	jobsMu.Lock()
	defer jobsMu.Unlock()
	j := jobs[pid]
	if j == nil || j.closed {
		return 0
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(j.h, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		return 0
	}
	return int(uint64(info.PeakJobMemoryUsed) >> 20)
}

type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys, availPhys uint64
	totalPage, availPage uint64
	totalVirt, availVirt uint64
	availExtendedVirtual uint64
}

// FreeMemoryMB is the physical memory this machine can still hand out, in MiB; 0 when unknown.
func FreeMemoryMB() int {
	m := memoryStatusEx{}
	m.length = uint32(unsafe.Sizeof(m))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0
	}
	return int(m.availPhys >> 20)
}
