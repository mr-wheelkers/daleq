//go:build windows

package proc

import (
	"errors"
	"syscall"
)

// HoldLock opens path with no sharing: nobody else can open it until release (or until the process dies).
func HoldLock(path string) (release func(), err error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		if errors.Is(err, syscall.Errno(32)) { // ERROR_SHARING_VIOLATION
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { syscall.CloseHandle(h) }, nil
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
