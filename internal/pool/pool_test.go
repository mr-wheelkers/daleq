package pool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)

func states(s *Set) string {
	var b []string
	for _, sl := range s.Slots {
		b = append(b, sl.Pool+"/"+sl.ID+"="+string(sl.State))
	}
	return strings.Join(b, " ")
}

func TestLeaseReleaseAndHealCycle(t *testing.T) {
	var s Set
	s.Sync("sim", []string{"b", "a"}, t0)
	if got := states(&s); got != "sim/a=ready sim/b=ready" {
		t.Fatal(got)
	}
	if ids := s.Lease("sim", 3, "j1", t0); ids != nil {
		t.Fatal("leased more than exist")
	}
	if got := states(&s); got != "sim/a=ready sim/b=ready" {
		t.Fatal("a failed lease left slots busy:", got)
	}
	ids := s.Lease("sim", 1, "j1", t0)
	if len(ids) != 1 || ids[0] != "a" || s.Free()["sim"] != 1 {
		t.Fatal(ids, s.Free())
	}
	s.Release("j1", true, t0)
	if got := states(&s); got != "sim/a=dirty sim/b=ready" {
		t.Fatal(got)
	}
	due := s.DueHeals(t0)
	if len(due) != 1 || due[0].ID != "a" || s.Slots[0].State != Healing || len(s.DueHeals(t0)) != 0 {
		t.Fatal(due, states(&s))
	}
	s.HealDone("sim", "a", nil, t0)
	if got := states(&s); got != "sim/a=ready sim/b=ready" {
		t.Fatal(got)
	}
}

func TestFailedHealsBackOffThenBreak(t *testing.T) {
	var s Set
	s.Sync("vm", []string{"x"}, t0)
	s.Lease("vm", 1, "j", t0)
	s.Release("j", true, t0)
	now := t0
	for i := 1; i <= MaxHealFailures; i++ {
		if len(s.DueHeals(now)) != 1 {
			t.Fatalf("heal %d not due at %s", i, now)
		}
		s.HealDone("vm", "x", errors.New("boom"), now)
		sl := s.Slots[0]
		if i < MaxHealFailures {
			if sl.State != Dirty || sl.RetryAt == nil || !sl.RetryAt.Equal(now.Add(time.Duration(i)*HealBackoff)) {
				t.Fatalf("after %d failures: %+v", i, sl)
			}
			if len(s.DueHeals(now.Add(time.Second))) != 0 {
				t.Fatal("retried before the backoff")
			}
			now = *sl.RetryAt
		} else if sl.State != Broken || sl.LastError != "boom" || s.Size("vm") != 0 {
			t.Fatalf("not broken: %+v", sl)
		}
	}
	if err := s.Reset("vm", "x", now); err != nil || s.Slots[0].State != Dirty || s.Slots[0].HealFailures != 0 {
		t.Fatal(err, s.Slots[0])
	}
}

func TestSyncKeepsBusyAndRecoverAfterRestart(t *testing.T) {
	var s Set
	s.Sync("sim", []string{"a", "b", "c"}, t0)
	s.Lease("sim", 2, "gone", t0) // a, b
	s.Lease("sim", 1, "alive", t0)
	s.Sync("sim", []string{"c", "d"}, t0) // a, b removed from config while busy
	if got := states(&s); got != "sim/a=busy sim/b=busy sim/c=busy sim/d=ready" {
		t.Fatal(got)
	}
	s.Slots[3].State = Healing // a heal was in flight when the daemon died
	s.Recover(func(job string) bool { return job == "alive" }, t0)
	if got := states(&s); got != "sim/a=dirty sim/b=dirty sim/c=busy sim/d=dirty" {
		t.Fatal(got)
	}
	if err := s.Reset("sim", "c", t0); err == nil {
		t.Fatal("reset a busy slot")
	}
	s.Drop(map[string]bool{})
	if got := states(&s); got != "sim/c=busy" {
		t.Fatal("drop removed a busy slot or kept others:", got)
	}
}

func TestNamesAndEnv(t *testing.T) {
	for name, ok := range map[string]bool{"sim": true, "avd-x86": true, "Sim": false, "": false, "a b": false, "9x": false} {
		if ValidName(name) != ok {
			t.Errorf("%q", name)
		}
	}
	if EnvVar("avd-x86") != "TASKD_SLOT_AVD_X86" {
		t.Fatal(EnvVar("avd-x86"))
	}
}

func TestCommandProviderHealAndTimeout(t *testing.T) {
	dir := t.TempDir()
	p := CommandProvider{Name: "sim", CommandConfig: CommandConfig{Slots: []string{"a"}, Heal: `echo "$TASKD_POOL/$TASKD_SLOT" > ` + filepath.Join(dir, "healed")}}
	log := filepath.Join(dir, "heal.log")
	if err := Heal(p, "a", log); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "healed")); string(b) != "sim/a\n" {
		t.Fatalf("%q", b)
	}
	if b, _ := os.ReadFile(log); !strings.Contains(string(b), "healed") {
		t.Fatal(string(b))
	}
	p.CommandConfig.Heal, p.HealTimeoutSec = "sleep 30 & sleep 30", 1
	start := time.Now()
	err := Heal(p, "a", log)
	if err == nil || !strings.Contains(err.Error(), "timed out") || time.Since(start) > 5*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
	p.CommandConfig.Heal = "exit 3"
	if err := Heal(p, "a", log); err == nil {
		t.Fatal("failing heal passed")
	}
	if _, err := (CommandProvider{Name: "x", CommandConfig: CommandConfig{Slots: []string{"a", "a"}}}).Provision(context.Background()); err == nil {
		t.Fatal("duplicate slot accepted")
	}
}
