package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	_ "github.com/mr-wheelkers/daleq/internal/plugins/shell"
	"github.com/mr-wheelkers/daleq/internal/suptest"
)

// Retries of failed heals wait HealBackoff × failures; tests shorten it.
func init() { HealBackoff = 50 * time.Millisecond }

func healsOf(slot string) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	n := 0
	for _, h := range fake.heals {
		if h == slot {
			n++
		}
	}
	return n
}

func TestFailedHealIsRetriedAfterABackoff(t *testing.T) {
	old := HealBackoff
	HealBackoff = 400 * time.Millisecond
	t.Cleanup(func() { HealBackoff = old })
	d := newDaemon(t, Config{})
	fake.mu.Lock()
	fake.failHeal["dev/2"] = 1
	fake.mu.Unlock()
	before := healsOf("dev/2")
	start := time.Now()
	if _, err := d.ResetSlot("dev/2"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first heal to fail", func() bool { return healsOf("dev/2") == before+1 && d.Pools()["dev"].Slots[1].Failures == 1 })
	time.Sleep(150 * time.Millisecond)
	if healsOf("dev/2") != before+1 {
		t.Fatal("retried before the backoff")
	}
	waitSlot(t, d, "dev", 2, plugin.SlotReady)
	if el := time.Since(start); el < HealBackoff {
		t.Fatalf("healed after %s, backoff is %s", el, HealBackoff)
	}
}

func TestBrokenPoolFailsQueuedJobsAndResetRecoversIt(t *testing.T) {
	d := newDaemon(t, Config{})
	fake.mu.Lock()
	fake.failHeal["dev/1"], fake.failHeal["dev/2"] = 100, 100
	fake.mu.Unlock()
	t.Cleanup(func() {
		fake.mu.Lock()
		fake.failHeal["dev/1"], fake.failHeal["dev/2"] = 0, 0
		fake.mu.Unlock()
	})
	d.ResetSlot("dev/1")
	d.ResetSlot("dev/2")
	queued, err := d.Submit(pluginReq(t, `{"mode":"pass"}`)) // accepted: the slots are healing, not broken yet
	if err != nil {
		t.Fatal(err)
	}
	waitSlot(t, d, "dev", 1, plugin.SlotBroken)
	waitSlot(t, d, "dev", 2, plugin.SlotBroken)
	v := waitDone(t, d, queued.ID)
	if v.State != model.Failed || !strings.Contains(v.KillReason, "0 usable") {
		t.Fatalf("%s %q", v.State, v.KillReason)
	}
	if _, err := d.Submit(pluginReq(t, `{"mode":"pass"}`)); !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "0 usable") {
		t.Fatalf("submit to a broken pool: %v", err)
	}

	// Someone fixes the device; reset heals it and it serves again.
	fake.mu.Lock()
	fake.failHeal["dev/1"] = 0
	fake.mu.Unlock()
	if _, err := d.ResetSlot("dev/1"); err != nil {
		t.Fatal(err)
	}
	waitSlot(t, d, "dev", 1, plugin.SlotReady)
	if s := d.Pools()["dev"].Slots[0]; s.Failures != 0 {
		t.Fatalf("%+v", s)
	}
	ok, err := d.Submit(pluginReq(t, `{"mode":"pass"}`))
	if err != nil {
		t.Fatal(err)
	}
	if v := waitDone(t, d, ok.ID); v.State != model.Succeeded {
		t.Fatal(v.State, v.KillReason)
	}
	for _, bad := range []string{"dev", "dev/9", "nope/1"} {
		if _, err := d.ResetSlot(bad); !errors.Is(err, ErrBadRequest) {
			t.Errorf("reset %q: %v", bad, err)
		}
	}
}

func shellConfig(t *testing.T, marker string) Config {
	t.Helper()
	cfg, _ := json.Marshal(map[string]any{"phones": map[string]any{
		"slots": []string{"p-a", "p-b"}, "heal": suptest.HostEcho("$DALEQ_POOL/$DALEQ_SLOT", marker)}})
	return Config{CPUBudget: 4, Plugins: map[string]json.RawMessage{"shell": cfg}}
}

func TestShellPoolGivesCommandsTheirSlotIDsAndHealsWithItsCommand(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "healed")
	d := newDaemon(t, shellConfig(t, marker))
	if p := d.Pools()["phones"]; p.Plugin != "shell" || strings.Join(p.IDs, ",") != "p-a,p-b" {
		t.Fatalf("%+v", p)
	}
	r := req(t, `echo "$DALEQ_SLOT_PHONES" > `+suptest.Path(filepath.Join(dir, "got")))
	r.Resources = map[string]int{"phones": 2}
	v, err := d.Submit(r)
	if err != nil {
		t.Fatal(err)
	}
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded {
		t.Fatal(v.State, v.KillReason)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "got")); strings.TrimSpace(string(b)) != "p-a,p-b" {
		t.Fatalf("DALEQ_SLOT_PHONES=%q", b)
	}

	// A run cut short dirties its slot; the shell heal command runs with the slot's id.
	cut := req(t, "sleep 30")
	cut.Resources, cut.TimeoutSec = map[string]int{"phones": 1}, 1
	c, _ := d.Submit(cut)
	if c = waitDone(t, d, c.ID); c.State != model.TimedOut {
		t.Fatal(c.State)
	}
	waitFor(t, "heal of p-a", func() bool {
		b, _ := os.ReadFile(marker)
		return strings.ReplaceAll(string(b), "\r", "") == "phones/p-a\n"
	})
	waitSlot(t, d, "phones", 1, plugin.SlotReady)

	// Reset by id works too.
	if _, err := d.ResetSlot("phones/p-b"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "heal of p-b", func() bool { b, _ := os.ReadFile(marker); return strings.Contains(string(b), "phones/p-b") })

	// Shell pools serve commands; the plugin runs no jobs of its own.
	if _, err := d.Submit(model.Request{Plugin: "shell", Cwd: dir, Key: "-"}); !errors.Is(err, ErrBadRequest) {
		t.Fatal(err)
	}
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
