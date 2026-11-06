//go:build windows

package store

import (
	"errors"
	"os"
	"path/filepath"
)

// ShortSocketDir is a per-user directory for sockets. %TEMP% is per user on Windows.
func ShortSocketDir() string { return filepath.Join(os.TempDir(), "taskd") }

func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New("not a directory")
	}
	return nil
}
