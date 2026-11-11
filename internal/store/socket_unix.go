//go:build !windows

package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// ShortSocketDir is a per-user directory with a short path for sockets: daleq in $XDG_RUNTIME_DIR when that is set
// to a short, private directory of this user (systemd's /run/user/<uid>), else /tmp/daleq-<uid>. Not os.TempDir:
// on macOS that is under /var/folders and already too long to help. A client and its daemon must see the same
// XDG_RUNTIME_DIR (or the same DALEQ_SOCKET) to find each other.
func ShortSocketDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(d) && len(d) <= MaxSocketPath-len("/daleq/0123456789ab.sock") &&
		checkPrivateDir(d) == nil {
		return filepath.Join(d, "daleq")
	}
	return "/tmp/daleq-" + strconv.Itoa(os.Getuid())
}

func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("is a symlink, not a directory")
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
