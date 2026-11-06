//go:build !windows

package server

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/store"
)

func liveLease(d *Daemon, id string) *Lease {
	for _, l := range d.Leases() {
		if l.ID == id && l.EndedAt == nil {
			return &l
		}
	}
	return nil
}

func endedLease(d *Daemon, id string) *Lease {
	for _, l := range d.Leases() {
		if l.ID == id && l.EndedAt != nil {
			return &l
		}
	}
	return nil
}

func TestLeaseGivesTheSlotAndReleaseHealsIt(t *testing.T) {
	d := newDaemon(t, Config{})
	l, err := d.AcquireLease(LeaseRequest{Pool: "dev", Holder: "session-1", Note: "screenshots"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(l.ID, "lease-") || l.Pool != "dev" || l.Slot != 1 || l.SlotID != "1" || l.EnvVar != "DALEQ_SLOT_DEV" {
		t.Fatalf("%+v", l)
	}
	if l.TTLSec != 120 || l.LapseSec != 900 || l.MaxSec != 7200 || l.EndsAt == nil {
		t.Fatalf("defaults: %+v", l)
	}
	sl := d.Pools()["dev"].Slots[0]
	if sl.State != plugin.SlotBusy || sl.Lease == nil || sl.Lease.Holder != "session-1" || sl.Job != "" {
		t.Fatalf("%+v", sl)
	}
	if _, err := d.ResetSlot("dev/1"); !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), l.ID) {
		t.Fatalf("reset of a leased slot: %v", err)
	}

	// A job meanwhile takes the other slot, not the leased one.
	v, err := d.Submit(pluginReq(t, `{"mode":"pass"}`))
	if err != nil {
		t.Fatal(err)
	}
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded || v.Slots[0].Index != 2 {
		t.Fatalf("%s on %v", v.State, v.Slots)
	}

	before := healsOf("dev/1")
	time.Sleep(200 * time.Millisecond)
	r, err := d.ReleaseLease(l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.End != "released" || r.EndedAt == nil || r.HeldSec <= 0 || r.ActiveSec <= 0 {
		t.Fatalf("%+v", r)
	}
	waitSlot(t, d, "dev", 1, plugin.SlotReady)
	if healsOf("dev/1") != before+1 {
		t.Fatal("released slot was not healed")
	}
	if again, err := d.ReleaseLease(l.ID); err != nil || again.End != "released" {
		t.Fatalf("second release: %v %+v", err, again)
	}
	if _, err := d.RenewLeases([]string{l.ID}); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "released") {
		t.Fatalf("renew after release: %v", err)
	}
	if p := d.Pools()["dev"]; len(p.Recent) != 1 || p.Recent[0].ID != l.ID {
		t.Fatalf("recent: %+v", p.Recent)
	}
	if _, err := d.AcquireLease(LeaseRequest{Pool: "nope"}, 0); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("unknown pool: %v", err)
	}
}

func TestLeaseRenewedByCallsAndLapsesWhenQuiet(t *testing.T) {
	d := newDaemon(t, Config{})
	l, err := d.AcquireLease(LeaseRequest{Pool: "dev", TTLSec: 0.1, LapseSec: 0.4}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Any call that carries the lease id renews it.
	for i := 0; i < 8; i++ {
		time.Sleep(100 * time.Millisecond)
		if res := d.Handle(Request{Op: OpPing, Leases: []string{l.ID}}); !res.OK {
			t.Fatal(res.Error)
		}
	}
	live := liveLease(d, l.ID)
	if live == nil {
		t.Fatal("lapsed while its holder kept calling")
	}
	if live.Renewals != 8 || live.ActiveSec < 0.6 || live.HeldSec < 0.8 {
		t.Fatalf("meters: %+v", live)
	}
	before := healsOf("dev/1")
	waitFor(t, "the quiet lease to lapse", func() bool { return endedLease(d, l.ID) != nil })
	e := endedLease(d, l.ID)
	if !strings.HasPrefix(e.End, "lapsed") {
		t.Fatalf("%+v", e)
	}
	waitSlot(t, d, "dev", 1, plugin.SlotReady)
	if healsOf("dev/1") != before+1 {
		t.Fatal("lapsed slot was not healed")
	}
}

func TestLeaseEndsAtItsMaximumHoldTime(t *testing.T) {
	d := newDaemon(t, Config{})
	l, err := d.AcquireLease(LeaseRequest{Pool: "dev", MaxSec: 0.4}, 0)
	if err != nil {
		t.Fatal(err)
	}
	stop := time.Now().Add(3 * time.Second)
	for endedLease(d, l.ID) == nil && time.Now().Before(stop) {
		d.RenewLeases([]string{l.ID})
		time.Sleep(50 * time.Millisecond)
	}
	e := endedLease(d, l.ID)
	if e == nil || !strings.HasPrefix(e.End, "expired") {
		t.Fatalf("%+v", e)
	}
	waitSlot(t, d, "dev", 1, plugin.SlotReady)
}

func TestQueuedJobReclaimsOnlyALeaseQuietPastItsTTL(t *testing.T) {
	d := newDaemon(t, Config{})
	busy, err := d.AcquireLease(LeaseRequest{Pool: "dev", Holder: "busy-agent"}, 0) // default TTL 120s
	if err != nil {
		t.Fatal(err)
	}
	quiet, err := d.AcquireLease(LeaseRequest{Pool: "dev", Holder: "quiet-agent", TTLSec: 0.5}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AcquireLease(LeaseRequest{Pool: "dev"}, 0); !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "quiet-agent") {
		t.Fatalf("third lease of two slots: %v", err)
	}
	v, err := d.Submit(pluginReq(t, `{"mode":"pass"}`))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if s, _ := d.Status(v.ID); s.State != model.Queued || liveLease(d, quiet.ID) == nil {
		t.Fatalf("reclaimed before the TTL: %s", s.State)
	}
	v = waitDone(t, d, v.ID)
	if v.State != model.Succeeded || v.Slots[0].Index != quiet.Slot {
		t.Fatalf("%s on %v", v.State, v.Slots)
	}
	e := endedLease(d, quiet.ID)
	if e == nil || !strings.Contains(e.End, "reclaimed by job "+v.ID) {
		t.Fatalf("%+v", e)
	}
	if liveLease(d, busy.ID) == nil {
		t.Fatal("the lease in use was reclaimed too")
	}
	found := false
	for _, ev := range v.Events {
		found = found || strings.Contains(ev.What, "reclaimed lease "+quiet.ID)
	}
	if !found {
		t.Fatalf("no reclaim event: %+v", v.Events)
	}
}

func TestLeaseWaitsForAFreeSlot(t *testing.T) {
	d := newDaemon(t, Config{})
	a, _ := d.AcquireLease(LeaseRequest{Pool: "dev"}, 0)
	if _, err := d.AcquireLease(LeaseRequest{Pool: "dev"}, 0); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		d.ReleaseLease(a.ID)
	}()
	l, err := d.AcquireLease(LeaseRequest{Pool: "dev"}, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if l.Slot != a.Slot {
		t.Fatalf("got slot %d, want the released (and healed) %d", l.Slot, a.Slot)
	}
}

func TestLeaseSurvivesARestartAndLapsesOnItsOwnClock(t *testing.T) {
	paths := store.Paths{Root: t.TempDir()}
	d1, err := New(paths, Config{PollMillis: 30}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	keep, err := d1.AcquireLease(LeaseRequest{Pool: "dev", Holder: "s1"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	short, err := d1.AcquireLease(LeaseRequest{Pool: "dev", Holder: "s2", TTLSec: 0.2, LapseSec: 0.5}, 0)
	if err != nil {
		t.Fatal(err)
	}
	d1.RenewLeases([]string{keep.ID})

	d2, err := New(paths, Config{PollMillis: 30}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{keep.ID, short.ID} {
		l := liveLease(d2, id)
		if l == nil {
			t.Fatalf("lease %s lost in the restart", id)
		}
		if id == keep.ID && (l.Holder != "s1" || l.Renewals != 1) {
			t.Fatalf("%+v", l)
		}
	}
	if s := d2.Pools()["dev"].Slots; s[0].State != plugin.SlotBusy || s[1].State != plugin.SlotBusy {
		t.Fatalf("leased slots after restart: %s %s", s[0].State, s[1].State)
	}
	d2.SignalSupervisor = func(int) {}
	d2.Start()
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(d2.Stop) }
	t.Cleanup(stop)
	waitFor(t, "the short lease to lapse", func() bool { return endedLease(d2, short.ID) != nil })
	waitSlot(t, d2, "dev", short.Slot, plugin.SlotReady)
	if _, err := d2.RenewLeases([]string{keep.ID}); err != nil {
		t.Fatal(err)
	}

	// Ended leases are remembered across restarts too.
	stop()
	d3, err := New(paths, Config{PollMillis: 30}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	if endedLease(d3, short.ID) == nil || liveLease(d3, keep.ID) == nil {
		t.Fatalf("%+v", d3.Leases())
	}
}

func TestLeaseOpsOverHandle(t *testing.T) {
	d := newDaemon(t, Config{})
	res := d.Handle(Request{Op: OpLease, LeaseReq: &LeaseRequest{Pool: "dev", Holder: "h"}})
	if !res.OK || res.Lease == nil {
		t.Fatalf("%+v", res)
	}
	id := res.Lease.ID
	if res = d.Handle(Request{Op: OpRenew, Leases: []string{id}}); !res.OK || len(res.Leases) != 1 || res.Leases[0].Renewals != 1 {
		t.Fatalf("%+v", res)
	}
	if res = d.Handle(Request{Op: OpLeases}); !res.OK || len(res.Leases) != 1 {
		t.Fatalf("%+v", res)
	}
	d.Handle(Request{Op: OpLease, LeaseReq: &LeaseRequest{Pool: "dev"}})
	if res = d.Handle(Request{Op: OpLease, LeaseReq: &LeaseRequest{Pool: "dev"}}); res.OK || res.Code != "busy" {
		t.Fatalf("%+v", res)
	}
	if res = d.Handle(Request{Op: OpRelease, Ref: id}); !res.OK || res.Lease.End != "released" {
		t.Fatalf("%+v", res)
	}
	if res = d.Handle(Request{Op: OpRenew, Leases: []string{id}}); res.OK || res.Code != "not_found" {
		t.Fatalf("%+v", res)
	}
	if res = d.Handle(Request{Op: OpRelease, Ref: "lease-nope"}); res.Code != "not_found" {
		t.Fatalf("%+v", res)
	}
}
