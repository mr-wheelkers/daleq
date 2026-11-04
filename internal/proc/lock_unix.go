//go:build !windows

package proc

import (
	"errors"
	"os"
	"syscall"
)

// HoldLock takes an exclusive advisory lock on path and keeps it until release (or until the process dies, which
// is the point: a held lock proves its holder is alive, whatever pid numbers have been reused since).
func HoldLock(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// LockHeld reports whether someone holds the lock on path.
func LockHeld(path string) bool {
	release, err := HoldLock(path)
	if err != nil {
		return errors.Is(err, ErrLocked)
	}
	release()
	return false
}
