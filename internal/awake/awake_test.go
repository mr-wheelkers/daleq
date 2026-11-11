package awake

import (
	"errors"
	"testing"
	"time"
)

type fake struct {
	holds, releases int
	fail            error
	done            chan struct{}
}

func (f *fake) Hold(string) (Held, error) {
	if f.fail != nil {
		return Held{}, f.fail
	}
	f.holds++
	f.done = make(chan struct{})
	return Held{Release: func() { f.releases++ }, Done: f.done}, nil
}

func TestKeeperHoldsOnceAndReleases(t *testing.T) {
	f := &fake{}
	k := &Keeper{H: f}
	now := time.Now()
	for i := 0; i < 3; i++ {
		if err := k.Set(true, "2 jobs running", now); err != nil {
			t.Fatal(err)
		}
	}
	if s := k.State(); !s.Held || s.Reason != "2 jobs running" || f.holds != 1 {
		t.Fatalf("%+v holds=%d", s, f.holds)
	}
	k.Set(false, "", now)
	k.Set(false, "", now)
	if s := k.State(); s.Held || f.releases != 1 {
		t.Fatalf("%+v releases=%d", s, f.releases)
	}
}

func TestKeeperBacksOffAfterAFailure(t *testing.T) {
	f := &fake{fail: errors.New("no logind")}
	k := &Keeper{H: f}
	now := time.Now()
	if err := k.Set(true, "x", now); err == nil {
		t.Fatal("want the error")
	}
	f.fail = nil
	if err := k.Set(true, "x", now.Add(time.Second)); err == nil || f.holds != 0 {
		t.Fatal("retried at once")
	}
	if s := k.State(); s.Error != "no logind" {
		t.Fatalf("%+v", s)
	}
	if err := k.Set(true, "x", now.Add(2*retryAfter)); err != nil || f.holds != 1 || k.State().Error != "" {
		t.Fatalf("no retry after the back-off: %v", err)
	}
}

func TestKeeperRetakesAHoldWhoseHelperDied(t *testing.T) {
	f := &fake{}
	k := &Keeper{H: f}
	now := time.Now()
	k.Set(true, "x", now)
	close(f.done) // caffeinate killed by someone
	if err := k.Set(true, "x", now); err != nil || f.holds != 2 || f.releases != 1 || !k.State().Held {
		t.Fatalf("holds=%d releases=%d %+v", f.holds, f.releases, k.State())
	}
}
