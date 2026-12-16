package server

import (
	"testing"
	"time"
)

// A fetch that failed once (a full disk, a lock) must not keep jobs away from the node for good: nothing but a
// job sent there can find out that fetching works again.
func TestFailedFetchIsForgottenAfterAWhile(t *testing.T) {
	a := &NodeAgent{learned: make(chan learned, 4)}
	key := "git:github.com/o/r.git"
	now := time.Now()
	a.learned <- learned{key, false}
	a.collectLearnedAt(now)
	if ok, known := a.Info.Access[key]; !known || ok {
		t.Fatalf("after a failure: %v", a.Info.Access)
	}
	a.collectLearnedAt(now.Add(fetchRetryAfter - time.Second))
	if _, known := a.Info.Access[key]; !known {
		t.Fatal("forgotten too early")
	}
	a.collectLearnedAt(now.Add(fetchRetryAfter))
	if _, known := a.Info.Access[key]; known {
		t.Fatalf("still remembered: %v", a.Info.Access)
	}
	// A fetch that worked stays known.
	a.learned <- learned{key, true}
	a.collectLearnedAt(now)
	a.collectLearnedAt(now.Add(24 * time.Hour))
	if !a.Info.Access[key] {
		t.Fatalf("a working fetch was forgotten: %v", a.Info.Access)
	}
}
