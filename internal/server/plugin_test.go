package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
)

// fakePlugin has a pool "dev" of two slots. A job's args say what to do; heals are logged in the job's cwd.
type fakePlugin struct {
	mu       sync.Mutex
	heals    []string
	failHeal map[string]int // slot → heals left to fail
}

type fakeArgs struct {
	Mode  string `json:"mode"` // pass, fail, infra, silent, count
	Sleep string `json:"sleep"`
}

func (f *fakePlugin) Name() string { return "fake" }
func (f *fakePlugin) Pools(json.RawMessage) ([]plugin.PoolSpec, error) {
	return []plugin.PoolSpec{{Name: "dev", Size: 2}}, nil
}
func (f *fakePlugin) Prepare(_ context.Context, r plugin.PrepareRequest) (plugin.Prepared, error) {
	var a fakeArgs
	if err := json.Unmarshal(r.Args, &a); err != nil {
		return plugin.Prepared{}, err
	}
	if a.Mode == "" {
		return plugin.Prepared{}, errors.New("mode is required")
	}
	return plugin.Prepared{Resources: map[string]int{"dev": 1}}, nil
}
func (f *fakePlugin) Run(ctx context.Context, env plugin.Env, job plugin.Job) plugin.Result {
	var a fakeArgs
	json.Unmarshal(job.Args, &a)
	env.Phase("working on " + job.Slots[0].ID())
	switch a.Mode {
	case "silent":
		r := env.Exec(ctx, []string{"sleep", "30"}, plugin.ExecOptions{IdleTimeout: time.Second})
		if r.IdleKilled {
			return plugin.Result{Status: plugin.Timeout, Summary: "hung"}
		}
	case "infra":
		return plugin.Result{Status: plugin.Infra, Summary: "device died"}
	case "count": // reports "step N/M" lines as progress while the step runs
		env.Progress("setup", 1, 0) // outside a step: written at once, then cleared by the next phase
		env.Phase("counting")
		r := env.Exec(ctx, []string{"sh", "-c", "echo step 1/3; echo step 2/3; sleep " + a.Sleep}, plugin.ExecOptions{
			OnLine: func(l string) {
				var done, total int
				if _, err := fmt.Sscanf(l, "step %d/%d", &done, &total); err == nil {
					env.Progress("steps", done, total)
				}
			}})
		if !r.OK() {
			return plugin.Result{Status: plugin.Infra, Summary: fmt.Sprintf("step exit %d", r.ExitCode)}
		}
		return plugin.Result{Status: plugin.Passed, Summary: "counted"}
	}
	sleep := a.Sleep
	if sleep == "" {
		sleep = "0"
	}
	r := env.Exec(ctx, []string{"sh", "-c", "echo step on " + job.Slots[0].ID() + "; sleep " + sleep}, plugin.ExecOptions{Capture: true})
	if !r.OK() {
		return plugin.Result{Status: plugin.Infra, Summary: fmt.Sprintf("step exit %d", r.ExitCode)}
	}
	if a.Mode == "fail" {
		return plugin.Result{Status: plugin.Failed, Summary: "1 failed", Failures: []plugin.Failure{{ID: "T/a", Message: "boom"}}}
	}
	return plugin.Result{Status: plugin.Passed, Summary: "ok: " + strings.TrimSpace(r.Output), Counts: map[string]int{"passed": 3}}
}
func (f *fakePlugin) Heal(ctx context.Context, env plugin.Env, s plugin.Slot) error {
	f.mu.Lock()
	f.heals = append(f.heals, s.ID())
	left := f.failHeal[s.ID()]
	if left > 0 {
		f.failHeal[s.ID()] = left - 1
	}
	f.mu.Unlock()
	if r := env.Exec(ctx, []string{"true"}, plugin.ExecOptions{}); !r.OK() {
		return errors.New("true failed")
	}
	if left > 0 {
		return errors.New("still broken")
	}
	return nil
}

var fake = &fakePlugin{failHeal: map[string]int{}}

func init() { plugin.Register(fake) }

func pluginReq(t *testing.T, args string) model.Request {
	return model.Request{Plugin: "fake", Args: json.RawMessage(args), Cwd: t.TempDir(), Key: "-"}
}

func waitSlot(t *testing.T, d *Daemon, pool string, i int, want plugin.SlotState) {
	t.Helper()
	for n := 0; n < 400; n++ {
		if d.Pools()[pool].Slots[i-1].State == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("slot %s/%d is %s, want %s", pool, i, d.Pools()[pool].Slots[i-1].State, want)
}

func resultOf(t *testing.T, v model.View) plugin.Result {
	t.Helper()
	var r plugin.Result
	if err := json.Unmarshal(v.Result, &r); err != nil {
		t.Fatalf("no result: %v (%s)", err, v.Result)
	}
	return r
}

func TestPluginJobLeasesASlotAndReportsItsResult(t *testing.T) {
	d := newDaemon(t, Config{})
	v, err := d.Submit(pluginReq(t, `{"mode":"pass"}`))
	if err != nil {
		t.Fatal(err)
	}
	v = waitDone(t, d, v.ID)
	r := resultOf(t, v)
	if v.State != model.Succeeded || r.Status != plugin.Passed || r.Counts["passed"] != 3 || !strings.Contains(r.Summary, "step on dev/1") {
		t.Fatalf("%s %+v", v.State, r)
	}
	if len(v.Slots) != 1 || v.Slots[0].String() != "dev/1" || v.Request.Cmd != "[fake]" {
		t.Fatalf("%+v %s", v.Slots, v.Request.Cmd)
	}
	waitSlot(t, d, "dev", 1, plugin.SlotReady)
	log, _ := os.ReadFile(d.Paths.Log(v.ID))
	if !strings.Contains(string(log), "phase: working on dev/1") || !strings.Contains(string(log), "$ sh -c echo step") {
		t.Fatalf("%s", log)
	}

	f, _ := d.Submit(pluginReq(t, `{"mode":"fail"}`))
	f = waitDone(t, d, f.ID)
	if f.State != model.Failed || *f.ExitCode != 1 || len(resultOf(t, f).Failures) != 1 {
		t.Fatalf("%s %v", f.State, f.ExitCode)
	}
	waitSlot(t, d, "dev", 1, plugin.SlotReady) // a test failure does not dirty the device
}

func TestSlotsLimitConcurrency(t *testing.T) {
	d := newDaemon(t, Config{CPUBudget: 8})
	var ids []string
	for i := 0; i < 3; i++ {
		v, _ := d.Submit(pluginReq(t, `{"mode":"pass","sleep":"1.5"}`))
		ids = append(ids, v.ID)
	}
	// Once the pool's two slots are taken, the third job waits. Not a fixed pause: on a busy machine the first
	// jobs may take longer than one to start, or have ended before it is over.
	for n := 0; ; n++ {
		a, _ := d.Status(ids[0])
		b, _ := d.Status(ids[1])
		if a.State == model.Running && b.State == model.Running {
			break
		}
		if n == 400 || a.State.Terminal() || b.State.Terminal() {
			t.Fatalf("the first two jobs should run together: %s, %s", a.State, b.State)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if s, _ := d.Status(ids[2]); s.State != model.Queued {
		t.Fatalf("third job should wait for a slot: %s", s.State)
	}
	for _, id := range ids {
		if v := waitDone(t, d, id); v.State != model.Succeeded {
			t.Fatal(v.State, v.KillReason)
		}
	}
}

func TestInfraFailureHealsTheSlotAndBrokenSlotsAreSkipped(t *testing.T) {
	d := newDaemon(t, Config{})
	v, _ := d.Submit(pluginReq(t, `{"mode":"infra"}`))
	v = waitDone(t, d, v.ID)
	if v.State != model.Failed || *v.ExitCode != 4 {
		t.Fatalf("%s %v", v.State, v.ExitCode)
	}
	waitSlot(t, d, "dev", 1, plugin.SlotReady)
	fake.mu.Lock()
	healed := strings.Join(fake.heals, ",")
	fake.mu.Unlock()
	if !strings.Contains(healed, "dev/1") {
		t.Fatalf("heals: %s", healed)
	}

	// dev/2 cannot be healed: after HealAttempts it is broken and jobs use dev/1 only.
	fake.mu.Lock()
	fake.failHeal["dev/2"] = 100
	fake.mu.Unlock()
	a, _ := d.Submit(pluginReq(t, `{"mode":"pass","sleep":"1"}`))
	b, _ := d.Submit(pluginReq(t, `{"mode":"silent"}`))
	if v := waitDone(t, d, b.ID); v.State != model.TimedOut || v.Slots[0].String() != "dev/2" {
		t.Fatalf("%s %v", v.State, v.Slots)
	}
	waitDone(t, d, a.ID)
	waitSlot(t, d, "dev", 2, plugin.SlotBroken)
	c, _ := d.Submit(pluginReq(t, `{"mode":"pass"}`))
	if v := waitDone(t, d, c.ID); v.State != model.Succeeded || v.Slots[0].String() != "dev/1" {
		t.Fatalf("%s %v", v.State, v.Slots)
	}
}

func TestPluginRequestValidation(t *testing.T) {
	d := newDaemon(t, Config{})
	if _, err := d.Submit(model.Request{Plugin: "nope", Cwd: t.TempDir()}); !errors.Is(err, ErrBadRequest) {
		t.Fatal(err)
	}
	if _, err := d.Submit(pluginReq(t, `{}`)); err == nil || !strings.Contains(err.Error(), "mode is required") {
		t.Fatal(err)
	}
	r := pluginReq(t, `{"mode":"pass"}`)
	r.Resources = map[string]int{"dev": 3}
	if _, err := d.Submit(r); err == nil || !strings.Contains(err.Error(), "2 usable") {
		t.Fatal(err)
	}
}

func TestDirtySlotIsHealedAfterRestart(t *testing.T) {
	d := newDaemon(t, Config{})
	d.mu.Lock()
	d.pools["dev"].Slots[0] = &Slot{State: plugin.SlotBusy, Job: "gone"} // busy with a job that no longer exists
	d.savePoolsLocked()
	d.mu.Unlock()
	d2, err := New(d.Paths, Config{PollMillis: 30}, inProcess)
	if err != nil {
		t.Fatal(err)
	}
	if st := d2.Pools()["dev"].Slots[0].State; st != plugin.SlotHeal {
		t.Fatalf("restored busy slot should be healing, is %s", st)
	}
	if _, err := os.Stat(filepath.Join(d.Paths.Root, "pools.json")); err != nil {
		t.Fatal(err)
	}
}
