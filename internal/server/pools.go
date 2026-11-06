package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/pool"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// loadPools reads pools.json and turns config.json's pools into providers. Compiled-in plugins add theirs to
// d.Providers before Start.
func (d *Daemon) loadPools() {
	d.Providers = map[string]pool.Provider{}
	for name, c := range d.Config.Pools {
		if !pool.ValidName(name) {
			d.Logf("pool %q ignored: names are lowercase letters, digits, - and _", name)
			continue
		}
		d.Providers[name] = pool.CommandProvider{Name: name, CommandConfig: c}
	}
	if err := store.ReadJSON(d.Paths.Pools(), &d.pools); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.Logf("pools.json unreadable, starting from fresh slots: %v", err)
		d.pools = pool.Set{}
	}
}

// provisionPools asks every provider for its slots, then fixes up what a previous daemon left. Called by Start,
// outside the lock: provisioning may be slow (creating simulators, booting VMs).
func (d *Daemon) provisionPools() {
	slots := map[string][]string{}
	for name, p := range d.Providers {
		ids, err := p.Provision(context.Background())
		if err != nil {
			d.Logf("pool %s: provision failed: %v", name, err)
			continue
		}
		slots[name] = ids
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.Now()
	keep := map[string]bool{}
	for name := range d.Providers {
		keep[name] = true
	}
	d.pools.Drop(keep)
	for name, ids := range slots {
		d.pools.Sync(name, ids, now)
	}
	d.pools.Recover(func(id string) bool {
		j := d.jobs[id]
		return j != nil && j.State.Active()
	}, now)
	d.savePoolsLocked()
}

func (d *Daemon) savePoolsLocked() {
	if len(d.pools.Slots) == 0 && len(d.Providers) == 0 {
		return
	}
	if err := store.WriteJSON(d.Paths.Pools(), d.pools); err != nil {
		d.Logf("save pools: %v", err)
	}
}

// checkResources validates a request's resources by name and count; the size check needs the lock.
func (d *Daemon) checkResources(r model.Request) error {
	for name, n := range r.Resources {
		if _, ok := d.Providers[name]; !ok {
			return fmt.Errorf("%w %q (configure it under pools in config.json)", pool.ErrNoPool, name)
		}
		if n < 1 {
			return fmt.Errorf("resource %s: count must be at least 1", name)
		}
	}
	return nil
}

// resourcesFitLocked reports why a request can never run with the pools as they are, or "".
func (d *Daemon) unservableLocked(r model.Request) string {
	for _, name := range sortedKeys(r.Resources) {
		if size := d.pools.Size(name); r.Resources[name] > size {
			return fmt.Sprintf("needs %d %s slot(s), the pool has %d usable", r.Resources[name], name, size)
		}
	}
	return ""
}

// leaseLocked leases a job's slots and returns the environment variables naming them. All or nothing.
func (d *Daemon) leaseLocked(j *model.Job, now time.Time) (map[string]string, bool) {
	if len(j.Request.Resources) == 0 {
		return nil, true
	}
	env := map[string]string{}
	j.Slots = map[string][]string{}
	for _, name := range sortedKeys(j.Request.Resources) {
		ids := d.pools.Lease(name, j.Request.Resources[name], j.ID, now)
		if ids == nil {
			d.pools.Release(j.ID, false, now)
			j.Slots = nil
			return nil, false
		}
		j.Slots[name] = ids
		env[pool.EnvVar(name)] = strings.Join(ids, ",")
	}
	d.savePoolsLocked()
	return env, true
}

// releaseLocked returns a finished job's slots. A run that was cut short may have left them half-used.
func (d *Daemon) releaseLocked(j *model.Job, now time.Time) {
	if len(j.Slots) == 0 {
		return
	}
	dirty := false
	switch j.State {
	case model.TimedOut, model.IdleKilled, model.Cancelled, model.Orphaned:
		dirty = true
	}
	d.pools.Release(j.ID, dirty, now)
	d.savePoolsLocked()
}

// startHealsLocked starts healing every dirty slot that is due.
func (d *Daemon) startHealsLocked(now time.Time) {
	due := d.pools.DueHeals(now)
	if len(due) == 0 {
		return
	}
	d.savePoolsLocked()
	for _, sl := range due {
		p := d.Providers[sl.Pool]
		if p == nil {
			continue
		}
		go d.heal(p, sl.Pool, sl.ID)
	}
}

func (d *Daemon) heal(p pool.Provider, name, id string) {
	logPath := d.Paths.HealLog(name, id)
	_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
	err := pool.Heal(p, id, logPath)
	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		d.Logf("pool %s: heal of %s failed: %v (log: %s)", name, id, err, logPath)
	}
	d.pools.HealDone(name, id, err, d.Now())
	d.savePoolsLocked()
	d.scheduleLocked()
	d.notifyLocked()
}

// Pools returns every slot.
func (d *Daemon) Pools() []pool.Slot {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pools.Snapshot()
}

// ResetSlot sends a slot (e.g. a broken one someone fixed) back to healing. ref is POOL/SLOT.
func (d *Daemon) ResetSlot(ref string) ([]pool.Slot, error) {
	name, id, ok := strings.Cut(ref, "/")
	if !ok {
		return nil, fmt.Errorf("%w: slot is POOL/SLOT, not %q", ErrBadRequest, ref)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.pools.Reset(name, id, d.Now()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	d.savePoolsLocked()
	d.startHealsLocked(d.Now())
	d.notifyLocked()
	return d.pools.Snapshot(), nil
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
