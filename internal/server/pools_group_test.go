//go:build !windows

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
)

// groupPlugin has pools "pa" and "pb" of 2 slots each, at most 2 devices up across both. It tracks which devices
// are up the way a simulator would be: a warm heal boots one, a park shuts it down.
type groupPlugin struct {
	mu    sync.Mutex
	up    map[string]bool
	most  int      // the most devices up at once
	heals []string // "warm pa/1", "park pb/2", "repair pa/1"
}

func (g *groupPlugin) Name() string { return "gfake" }
func (g *groupPlugin) Pools(json.RawMessage) ([]plugin.PoolSpec, error) {
	return []plugin.PoolSpec{{Name: "pa", Size: 2, Group: "dev", GroupMax: 2}, {Name: "pb", Size: 2, Group: "dev", GroupMax: 2}}, nil
}
func (g *groupPlugin) Prepare(_ context.Context, r plugin.PrepareRequest) (plugin.Prepared, error) {
	var a struct{ Pool string }
	json.Unmarshal(r.Args, &a)
	return plugin.Prepared{Args: r.Args, Resources: map[string]int{a.Pool: 1}}, nil
}
func (g *groupPlugin) Run(ctx context.Context, env plugin.Env, job plugin.Job) plugin.Result {
	var a struct{ Sleep string }
	json.Unmarshal(job.Args, &a)
	g.mu.Lock()
	up := g.up[job.Slots[0].ID()]
	g.mu.Unlock()
	if !up {
		return plugin.Result{Status: plugin.Failed, Summary: job.Slots[0].ID() + " was handed out while down"}
	}
	if a.Sleep != "" {
		env.Exec(ctx, []string{"sleep", a.Sleep}, plugin.ExecOptions{})
	}
	return plugin.Result{Status: plugin.Passed, Summary: "ran on " + job.Slots[0].ID()}
}
func (g *groupPlugin) Heal(_ context.Context, _ plugin.Env, s plugin.Slot) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	mode := string(s.Mode)
	switch s.Mode {
	case plugin.SlotPark:
		delete(g.up, s.ID())
	case plugin.SlotRepair:
		mode = "repair"
		g.up[s.ID()] = true
	default:
		g.up[s.ID()] = true
	}
	g.heals = append(g.heals, mode+" "+s.ID())
	if len(g.up) > g.most {
		g.most = len(g.up)
	}
	return nil
}

func (g *groupPlugin) state() (heals string, up []string, most int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k := range g.up {
		up = append(up, k)
	}
	sort.Strings(up)
	return strings.Join(g.heals, ", "), up, g.most
}

var gfake = &groupPlugin{up: map[string]bool{}}

func init() { plugin.Register(gfake) }

func groupReq(t *testing.T, pool, sleep string) model.Request {
	return model.Request{Plugin: "gfake", Args: json.RawMessage(fmt.Sprintf(`{"pool":%q,"sleep":%q}`, pool, sleep)), Cwd: t.TempDir(), Key: "-"}
}

func TestGroupLimitBringsDevicesUpAndParksIdleOnes(t *testing.T) {
	gfake.mu.Lock()
	gfake.up, gfake.heals, gfake.most = map[string]bool{}, nil, 0
	gfake.mu.Unlock()
	d := newDaemon(t, Config{CPUBudget: 8})

	// A job on pa: pa/1 is brought up first, then the job runs on it, and it stays up afterwards.
	v, _ := d.Submit(groupReq(t, "pa", ""))
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded {
		t.Fatalf("%s %s", v.State, resultOf(t, v).Summary)
	}
	if heals, up, _ := gfake.state(); heals != "warm pa/1" || strings.Join(up, ",") != "pa/1" {
		t.Fatalf("heals %q, up %v", heals, up)
	}
	if !d.Pools()["pa"].Slots[0].Up {
		t.Fatal("pa/1 should stay up after the job")
	}

	// Two jobs on pb at once: pb/1 comes up (2 up), then the group is full, so idle pa/1 is parked for pb/2.
	b1, _ := d.Submit(groupReq(t, "pb", "1"))
	b2, _ := d.Submit(groupReq(t, "pb", "1"))
	for _, id := range []string{b1.ID, b2.ID} {
		if v := waitDone(t, d, id); v.State != model.Succeeded {
			t.Fatalf("%s %s", v.State, resultOf(t, v).Summary)
		}
	}
	heals, up, most := gfake.state()
	if !strings.Contains(heals, "park pa/1") || strings.Join(up, ",") != "pb/1,pb/2" || most > 2 {
		t.Fatalf("heals %q, up %v, most up at once %d", heals, up, most)
	}
	if p := d.Pools()["pa"]; p.Slots[0].Up || p.Slots[0].State != plugin.SlotReady {
		t.Fatalf("pa/1 should be parked and ready: %+v", p.Slots[0])
	}

	// An agent lease on pa waits while a pb device is parked and pa/1 is brought up again.
	l, err := d.AcquireLease(LeaseRequest{Pool: "pa", Holder: "test"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if l.Slot != 1 {
		t.Fatalf("lease got %s/%d", l.Pool, l.Slot)
	}
	if heals, up, most := gfake.state(); strings.Count(heals, "park pb/") != 1 || len(up) != 2 || most > 2 {
		t.Fatalf("heals %q, up %v, most %d", heals, up, most)
	}
}
