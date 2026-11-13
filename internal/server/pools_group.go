package server

import (
	"sort"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
)

// Pools with a group limit (plugin.PoolSpec.GroupMax), e.g. simulators of several kinds on a machine that can run
// only a few at once. Their slots are handed out only when up (booted). warmPoolsLocked runs before each
// scheduling pass: for every such pool that queued jobs or waiting leases need more of than it has up, it brings
// unused slots up (a warm heal) while the group has room, and otherwise parks (shuts down) an idle up slot of
// another pool of the group that has more up than is wanted of it. Devices stay up after use, so a pool that is
// used again gets its device at once; they are parked only when another pool needs the room.

// groupOf lists the pools sharing p's group on p's node.
func (d *Daemon) groupOf(p *Pool) []*Pool {
	var out []*Pool
	for _, q := range d.pools {
		if q.grouped() && q.Group == p.Group && q.Node == p.Node && q.Plugin == p.Plugin {
			out = append(out, q)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

// poolDemandLocked counts, per pool key, the slots that queued jobs and waiting agent leases want.
func (d *Daemon) poolDemandLocked() map[string]int {
	want := map[string]int{}
	for key, n := range d.leaseWaits {
		want[key] += n
	}
	for _, j := range d.jobs {
		r := j.Request
		if j.State != model.Queued || r.HealSlot != nil || len(r.Resources) == 0 {
			continue
		}
		for name, n := range r.Resources {
			for _, key := range d.demandKeysLocked(r, name) {
				want[key] += n
			}
		}
	}
	return want
}

// demandKeysLocked is where a queued job will look for a pool: its pinned node's, else this node's, else any.
func (d *Daemon) demandKeysLocked(r model.Request, name string) []string {
	if r.Node != "" {
		return []string{d.poolKey(r.Node, name)}
	}
	if _, ok := d.pools[name]; ok {
		return []string{name}
	}
	return d.poolsNamed(name)
}

// coming counts a pool's slots that are up and free, or on their way to it (being brought up or repaired).
func coming(p *Pool) int {
	n := 0
	for _, sl := range p.Slots {
		switch sl.State {
		case plugin.SlotReady:
			if sl.Up {
				n++
			}
		case plugin.SlotDirty, plugin.SlotHeal:
			if sl.HealMode != string(plugin.SlotPark) {
				n++
			}
		}
	}
	return n
}

// warmPoolsLocked brings up or parks slots of group-limited pools to meet demand (see above).
func (d *Daemon) warmPoolsLocked() {
	want := d.poolDemandLocked()
	keys := make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if p := d.pools[key]; p.grouped() {
			d.warmPoolLocked(key, p, want)
		}
	}
}

func (d *Daemon) warmPoolLocked(key string, p *Pool, want map[string]int) {
	have := coming(p)
	for have < want[key] {
		cold := -1
		for i, sl := range p.Slots {
			if sl.State == plugin.SlotReady && !sl.Up {
				cold = i
				break
			}
		}
		if cold < 0 {
			return // every slot is up, busy or broken: the job waits for one to be released
		}
		group := d.groupOf(p)
		up, parking := 0, 0
		for _, q := range group {
			for _, sl := range q.Slots {
				if sl.Up {
					up++
				}
				if sl.HealMode == string(plugin.SlotPark) && (sl.State == plugin.SlotDirty || sl.State == plugin.SlotHeal) {
					parking++
				}
			}
		}
		if up < p.GroupMax {
			sl := p.Slots[cold]
			sl.State, sl.Up, sl.HealMode, sl.Note = plugin.SlotDirty, true, string(plugin.SlotWarm), "brought up for a waiting job or lease"
			d.enqueueHealLocked(model.SlotRef{Pool: key, Index: cold + 1})
			d.savePoolsLocked()
			have++
			continue
		}
		if parking > 0 {
			return // room is on its way
		}
		// Park an idle up slot of the pool in the group with the most such slots beyond what is wanted of it.
		var victim *Pool
		vkey, vslot, surplus := "", -1, 0
		for _, q := range group {
			if q == p {
				continue
			}
			qkey := d.poolKey(q.Node, q.Name)
			idle, last := 0, -1
			for i, sl := range q.Slots {
				if sl.State == plugin.SlotReady && sl.Up {
					idle++
					last = i
				}
			}
			if s := idle - want[qkey]; s > surplus {
				victim, vkey, vslot, surplus = q, qkey, last, s
			}
		}
		if victim == nil {
			return // the group is full of devices in use or wanted: wait for one to be released
		}
		sl := victim.Slots[vslot]
		sl.State, sl.HealMode, sl.Note = plugin.SlotDirty, string(plugin.SlotPark), "parked: the "+p.Name+" pool needs a device"
		d.enqueueHealLocked(model.SlotRef{Pool: vkey, Index: vslot + 1})
		d.savePoolsLocked()
		return
	}
}
