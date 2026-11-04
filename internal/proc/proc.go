package proc

import "errors"

// ErrLocked means another live process holds the lock.
var ErrLocked = errors.New("locked by another process")
