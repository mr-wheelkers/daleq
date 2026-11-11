// Package awake keeps this machine from sleeping while daleq has work to finish. It never keeps the display on.
//
// One hold at a time, through a Keeper: the daemon says whether it wants the machine awake, and the Keeper takes or
// lets go of the system's hold. A hold dies with the daemon: on macOS and Linux it is a child process whose stdin is
// a pipe from the daemon (EOF ends it), on Windows a thread state of the daemon's own process.
package awake

import (
	"errors"
	"sync"
	"time"
)

// Holder takes the system's "don't sleep" hold.
type Holder interface {
	Hold(reason string) (Held, error)
}

// Held is one hold. Release is called once. Done, when not nil, is closed if the hold ended by itself (its helper
// process exited).
type Held struct {
	Release func()
	Done    <-chan struct{}
}

// System is this OS's holder.
var System Holder = system{}

// ErrUnsupported means this machine has no way for daleq to keep it awake (the error says why).
var ErrUnsupported = errors.New("keeping this machine awake is not supported here")

// Keeper holds the machine awake while wanted.
type Keeper struct {
	H Holder

	mu     sync.Mutex
	held   *Held
	since  time.Time
	reason string
	err    error
	errAt  time.Time
}

// State is what a Keeper is doing, for status and doctor.
type State struct {
	Held   bool      `json:"held"`
	Since  time.Time `json:"since,omitempty"`
	Reason string    `json:"reason,omitempty"`
	Error  string    `json:"error,omitempty"` // the last attempt to hold failed
}

// retryAfter spaces out attempts after a failed hold, so a missing tool is not run on every scheduling pass.
const retryAfter = time.Minute

// Set takes the hold when want is true and lets go of it when false. Calling it again with the same want only
// updates the reason. It returns the error of a failed hold (and keeps it for State).
func (k *Keeper) Set(want bool, reason string, now time.Time) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.held != nil && k.held.Done != nil {
		select {
		case <-k.held.Done: // the helper died: take it again below
			k.held.Release()
			k.held = nil
		default:
		}
	}
	if !want {
		if k.held != nil {
			k.held.Release()
			k.held = nil
		}
		k.reason, k.err = "", nil
		return nil
	}
	if k.held != nil {
		k.reason = reason
		return nil
	}
	if k.err != nil && now.Sub(k.errAt) < retryAfter {
		return k.err
	}
	h := k.H
	if h == nil {
		h = System
	}
	held, err := h.Hold(reason)
	if err != nil {
		k.err, k.errAt = err, now
		return err
	}
	k.held, k.since, k.reason, k.err = &held, now, reason, nil
	return nil
}

// State reports the hold.
func (k *Keeper) State() State {
	k.mu.Lock()
	defer k.mu.Unlock()
	s := State{Held: k.held != nil, Reason: k.reason}
	if s.Held {
		s.Since = k.since
	}
	if k.err != nil {
		s.Error = k.err.Error()
	}
	return s
}
