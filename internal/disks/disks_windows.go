//go:build windows

package disks

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// Space is the room on the disk of path, and an id that is the same for every path on that disk.
func Space(path string) (free, total uint64, id string, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, "", err
	}
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, nil); err != nil {
		return 0, 0, "", err
	}
	vol := make([]uint16, 64)
	if err := windows.GetVolumePathName(p, &vol[0], uint32(len(vol))); err != nil {
		return 0, 0, "", err
	}
	return free, total, windows.UTF16ToString(vol), nil
}

func candidates() []Disk {
	home, _ := os.UserHomeDir()
	out := []Disk{{Mount: home}}
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return out
	}
	for i := 0; i < 26; i++ {
		if mask&(1<<i) == 0 {
			continue
		}
		root := fmt.Sprintf("%c:\\", 'A'+i)
		p, _ := windows.UTF16PtrFromString(root)
		switch windows.GetDriveType(p) {
		case windows.DRIVE_FIXED:
			out = append(out, Disk{Mount: root})
		case windows.DRIVE_REMOVABLE:
			out = append(out, Disk{Mount: root, Removable: true})
		}
	}
	return out
}
