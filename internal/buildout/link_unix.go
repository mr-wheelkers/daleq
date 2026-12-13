//go:build !windows

package buildout

import (
	"fmt"
	"io/fs"
	"syscall"
)

// linkID identifies a file that has more than one name.
func linkID(fi fs.FileInfo) (string, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink < 2 {
		return "", false
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), true
}
