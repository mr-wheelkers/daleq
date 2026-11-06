//go:build !windows

package store

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
)

// ShortSocketDir is a per-user directory with a short path for sockets: /tmp/daleq-<uid>. Not os.TempDir: on macOS
// that is under /var/folders and already too long to help.
func ShortSocketDir() string { return "/tmp/daleq-" + strconv.Itoa(os.Getuid()) }

func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New("not a directory")
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot read its owner")
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("owned by uid %d, not %d", st.Uid, os.Getuid())
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("mode %o is open to other users", fi.Mode().Perm())
	}
	return nil
}
