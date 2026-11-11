//go:build darwin || linux

package awake

import (
	"testing"
	"time"
)

// The real holder on this machine, where it is supported: its helper keeps running while held and is gone after
// release. (It watches this hold's own helper: a daleq daemon running these tests may hold the machine too.)
func TestSystemHoldReleases(t *testing.T) {
	h, err := System.Hold("daleq test")
	if err != nil {
		t.Skipf("not supported here: %v", err)
	}
	select {
	case <-h.Done:
		t.Fatal("the helper ended while held")
	case <-time.After(500 * time.Millisecond):
	}
	h.Release()
	select {
	case <-h.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("the helper still runs after release")
	}
}
