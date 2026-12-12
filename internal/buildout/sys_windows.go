//go:build windows

package buildout

import (
	"io/fs"

	"golang.org/x/sys/windows"
)

// renameNeedsClosed: a directory with an open file in it cannot be renamed.
const renameNeedsClosed = true

// linkID: Windows tells the link count only of an open file, so linked artifacts count more than once there.
func linkID(fs.FileInfo) (string, bool) { return "", false }

func diskSpace(path string) (free, total uint64, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	err = windows.GetDiskFreeSpaceEx(p, &free, &total, nil)
	return free, total, err
}
