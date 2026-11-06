//go:build !windows

package server

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/pool"
)

func slotStates(d *Daemon) string {
	var b []string
	for _, s := range d.Pools() {
		b = append(b, s.ID+"="+string(s.State))
	}
	return strings.Join(b, " ")
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPoolSlotsLimitConcurrencyAndReachTheJob(t *testing.T) {
	out := t.TempDir()
	d := newDaemon(t, Config{CPUBudget: 8, Pools: map[string]pool.CommandConfig{"sim": {Slots: []string{"s1", "s2"}}}})
	var ids []string
	for i := 0; i < 3; i++ {
		r := req(t, `echo "$TASKD_SLOT_SIM" >> `+filepath.Join(out, "used")+`; sleep 0.6`)
		r.Resources = map[string]int{"sim": 1}
		v, err := d.Submit(r)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	time.Sleep(200 * time.Millisecond)
	running := 0
	for _, id := range ids {
		if v, _ := d.Status(id); v.State == model.Running {
			running++
		}
	}
	if running != 2 || slotStates(d) != "s1=busy s2=busy" {
		t.Fatalf("%d running, slots %s", running, slotStates(d))
	}
	for _, id := range ids {
		if v := waitDone(t, d, id); v.State != model.Succeeded || len(v.Slots["sim"]) != 1 {
			t.Fatalf("%+v", v.Job)
		}
	}
	used, _ := os.ReadFile(filepath.Join(out, "used"))
	if lines := strings.Fields(string(used)); len(lines) != 3 || !strings.Contains(string(used), "s1") || !strings.Contains(string(used), "s2") {
		t.Fatalf("slots seen by jobs: %q", used)
	}
	if slotStates(d) != "s1=ready s2=ready" {
		t.Fatal(slotStates(d))
	}
}

func TestBadResourceRequests(t *testing.T) {
	d := newDaemon(t, Config{Pools: map[string]pool.CommandConfig{"sim": {Slots: []string{"s1"}}}})
	for _, res := range []map[string]int{{"nope": 1}, {"sim": 2}, {"sim": 0}} {
		r := req(t, "true")
		r.Resources = res
		if _, err := d.Submit(r); !errors.Is(err, ErrBadRequest) {
			t.Errorf("%v: %v", res, err)
		}
	}
}

func TestCutShortRunDirtiesSlotAndHealRestoresIt(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "healed")
	d := newDaemon(t, Config{Pools: map[string]pool.CommandConfig{
		"sim": {Slots: []string{"s1"}, Heal: `sleep 0.3; echo "$TASKD_SLOT" >> ` + marker},
	}})
	r := req(t, "sleep 30")
	r.Resources, r.TimeoutSec = map[string]int{"sim": 1}, 1
	v, _ := d.Submit(r)
	next := req(t, "echo second")
	next.Resources = map[string]int{"sim": 1}
	v2, _ := d.Submit(next)
	if v = waitDone(t, d, v.ID); v.State != model.TimedOut {
		t.Fatal(v.State)
	}
	waitFor(t, "healing", func() bool { return slotStates(d) == "s1=healing" })
	if st, _ := d.Status(v2.ID); st.State != model.Queued {
		t.Fatalf("second job ran on an unhealed slot: %s", st.State)
	}
	if v2 = waitDone(t, d, v2.ID); v2.State != model.Succeeded {
		t.Fatal(v2.State)
	}
	if b, _ := os.ReadFile(marker); string(b) != "s1\n" {
		t.Fatalf("heal ran %q", b)
	}
	// A clean failure (the command's own exit code) does not dirty the slot.
	f := req(t, "exit 3")
	f.Resources = map[string]int{"sim": 1}
	fv, _ := d.Submit(f)
	waitDone(t, d, fv.ID)
	if slotStates(d) != "s1=ready" {
		t.Fatal(slotStates(d))
	}
}

func TestBrokenPoolFailsQueuedJobAndResetHeals(t *testing.T) {
	old := pool.HealBackoff
	pool.HealBackoff = 50 * time.Millisecond
	t.Cleanup(func() { pool.HealBackoff = old })
	flag := filepath.Join(t.TempDir(), "fixed")
	d := newDaemon(t, Config{Pools: map[string]pool.CommandConfig{"vm": {Slots: []string{"v1"}, Heal: "test -f " + flag}}})
	r := req(t, "sleep 30")
	r.Resources = map[string]int{"vm": 1}
	v, _ := d.Submit(r)
	waitFor(t, "running", func() bool { s, _ := d.Status(v.ID); return s.State == model.Running })
	q := req(t, "echo waiting")
	q.Resources = map[string]int{"vm": 1}
	qv, _ := d.Submit(q)
	d.Cancel(v.ID)
	waitFor(t, "broken", func() bool { return slotStates(d) == "v1=broken" })
	qv = waitDone(t, d, qv.ID)
	if qv.State != model.Failed || !strings.Contains(qv.KillReason, "has 0 usable") {
		t.Fatalf("%s %q", qv.State, qv.KillReason)
	}
	if _, err := d.Submit(q); !errors.Is(err, ErrBadRequest) {
		t.Fatal("accepted a job for a pool with no usable slots")
	}
	os.WriteFile(flag, nil, 0o644)
	if _, err := d.ResetSlot("vm/v1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ready after reset", func() bool { return slotStates(d) == "v1=ready" })
}

func TestRestartReleasesSlotsOfVanishedJobs(t *testing.T) {
	cfg := Config{Pools: map[string]pool.CommandConfig{"sim": {Slots: []string{"s1", "s2"}}}}
	d := newDaemon(t, cfg)
	r := req(t, "true")
	r.Resources = map[string]int{"sim": 1}
	v, _ := d.Submit(r)
	waitDone(t, d, v.ID)
	// Simulate a daemon that died with s2 leased to a job it never recorded, and s1 mid-heal.
	d.mu.Lock()
	d.pools.Lease("sim", 2, "ghost", d.Now())
	d.pools.Slots[0].State = pool.Healing
	d.savePoolsLocked()
	d.mu.Unlock()
	d2, err := New(d.Paths, cfg, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	d2.provisionPools()
	if got := slotStates(d2); got != "s1=dirty s2=dirty" {
		t.Fatal(got)
	}
}
