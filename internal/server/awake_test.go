//go:build !windows

package server

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/awake"
	"github.com/mr-wheelkers/daleq/internal/model"
)

// fakeHolder counts holds and releases instead of touching the machine.
type fakeHolder struct {
	mu              sync.Mutex
	holds, releases int
}

func (f *fakeHolder) Hold(string) (awake.Held, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holds++
	return awake.Held{Release: func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.releases++
	}}, nil
}

func (f *fakeHolder) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.holds, f.releases
}

func TestWhichJobsKeepTheMachineAwake(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		name string
		r    model.Request
		want bool
	}{
		{"build", model.Request{Cmd: "make"}, true},
		{"server", model.Request{Cmd: "npm run dev", Kind: model.IO, ReadyOn: "ready"}, false},
		{"poll", model.Request{Cmd: "curl x", Kind: model.IO}, false},
		{"download with output", model.Request{Cmd: "curl -o f x", Kind: model.IO, Outputs: []string{"f"}}, true},
		{"server asked to", model.Request{Cmd: "serve", ReadyOn: "up", KeepAwake: &yes}, true},
		{"build asked not to", model.Request{Cmd: "make", KeepAwake: &no}, false},
		{"heal", model.Request{Cmd: "reset", HealSlot: &model.SlotRef{Pool: "sim"}}, false},
	} {
		if got := CountsForAwake(c.r); got != c.want {
			t.Errorf("%s: counts=%v, want %v", c.name, got, c.want)
		}
	}
}

func TestDaemonHoldsWhileABuildRunsAndLetsGoAfter(t *testing.T) {
	f := &fakeHolder{}
	d := newDaemonWith(t, Config{}, func(d *Daemon) { d.Awake = f })
	v, err := d.Submit(model.Request{Cmd: "sleep 1", Cwd: t.TempDir(), Key: "-"})
	if err != nil {
		t.Fatal(err)
	}
	d.keepAwake()
	if st := d.AwakeStatus(); st.State != "held" || !strings.Contains(st.Reason, v.ID) || st.Until == nil {
		t.Fatalf("while running: %+v", st)
	}
	d.keepAwake()
	if h, _ := f.counts(); h != 1 {
		t.Fatalf("one hold for the whole run, got %d", h)
	}
	waitDone(t, d, v.ID)
	d.keepAwake()
	if h, r := f.counts(); h != 1 || r != 1 || d.AwakeStatus().State != "idle" {
		t.Fatalf("after: holds=%d releases=%d %+v", h, r, d.AwakeStatus())
	}
}

func TestServersDoNotHoldAndOffWins(t *testing.T) {
	f := &fakeHolder{}
	d := newDaemonWith(t, Config{}, func(d *Daemon) { d.Awake = f })
	srv, _ := d.Submit(model.Request{Cmd: "echo up; sleep 5", Cwd: t.TempDir(), Key: "-", Kind: model.IO, ReadyOn: "up"})
	d.keepAwake()
	if h, _ := f.counts(); h != 0 {
		t.Fatal("a dev server must not keep a laptop awake")
	}
	d.Cancel(srv.ID)

	off := newDaemonWith(t, Config{KeepAwake: "off"}, func(d *Daemon) { d.Awake = f })
	yes := true
	b, _ := off.Submit(model.Request{Cmd: "sleep 1", Cwd: t.TempDir(), Key: "-", KeepAwake: &yes})
	off.keepAwake()
	if h, _ := f.counts(); h != 0 || off.AwakeStatus().State != "off" {
		t.Fatalf("keep_awake off must win over a job's flag: holds=%d %+v", h, off.AwakeStatus())
	}
	waitDone(t, off, b.ID)
}

func TestTheCapReleasesAndRearmsWhenIdle(t *testing.T) {
	f := &fakeHolder{}
	var a awakeState
	t0 := time.Now()
	a.tick(f, "auto", 2, []string{"j1"}, t0)
	if _, capHit := a.tick(f, "auto", 2, []string{"j1"}, t0.Add(time.Hour)); capHit {
		t.Fatal("capped early")
	}
	if _, capHit := a.tick(f, "auto", 2, []string{"j1"}, t0.Add(2*time.Hour)); !capHit {
		t.Fatal("not capped at 2h")
	}
	if _, capHit := a.tick(f, "auto", 2, []string{"j1"}, t0.Add(3*time.Hour)); capHit {
		t.Fatal("the cap is reported once")
	}
	if h, r := f.counts(); h != 1 || r != 1 || a.status(f, "auto", 2).State != "capped" {
		t.Fatalf("holds=%d releases=%d %+v", h, r, a.status(f, "auto", 2))
	}
	a.tick(f, "auto", 2, nil, t0.Add(4*time.Hour)) // no work: re-armed
	a.tick(f, "auto", 2, []string{"j2"}, t0.Add(5*time.Hour))
	if h, _ := f.counts(); h != 2 {
		t.Fatalf("new work after an idle moment holds again: holds=%d", h)
	}
}

func TestSleepIsNoticedFromTheClocks(t *testing.T) {
	var a awakeState
	// The last tick: 2h ago by the wall clock, a moment ago by the monotonic one, as after a 2h sleep.
	a.lastWall, a.lastMono = time.Now().Round(0).Add(-2*time.Hour), time.Since(monoBase)
	slept, _ := a.tick(nil, "auto", 12, nil, time.Now())
	if slept == "" || !strings.HasPrefix(a.lastSleep, "slept 2h0m") {
		t.Fatalf("slept=%q last=%q", slept, a.lastSleep)
	}
	if slept, _ := a.tick(nil, "auto", 12, nil, time.Now()); slept != "" {
		t.Fatalf("a normal tick is not a sleep: %q", slept)
	}
}
