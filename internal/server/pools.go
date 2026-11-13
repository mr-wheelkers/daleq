package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Slot is one resource of a pool, as the daemon tracks it.
type Slot struct {
	State    plugin.SlotState `json:"state"`
	Job      string           `json:"job,omitempty"`   // the job using or healing it
	Lease    *Lease           `json:"lease,omitempty"` // the agent holding it (state busy, no job)
	Failures int              `json:"failures,omitempty"`
	Note     string           `json:"note,omitempty"`
	// Up: the slot's device is up (booted), as far as the daemon knows. Kept only for pools with a GroupMax, where
	// it counts against the group's limit. A slot being brought up counts as up; one being parked, until it is.
	Up bool `json:"up,omitempty"`
	// HealMode is the pending or running heal's mode (plugin.HealMode): warm, park, or "" to repair.
	HealMode string `json:"heal_mode,omitempty"`
}

// Pool is a plugin's set of slots on one node. Pools are keyed by name on the coordinator's own node and by
// name@node elsewhere ("sim", "sim@mac-mini"); jobs ask for the name and get the pool of the node they run on.
type Pool struct {
	Plugin string   `json:"plugin"`
	Node   string   `json:"node,omitempty"`
	Name   string   `json:"name,omitempty"`
	IDs    []string `json:"ids,omitempty"` // external slot ids, when the plugin names its slots
	Slots  []*Slot  `json:"slots"`
	Recent []*Lease `json:"recent_leases,omitempty"` // the last few agent leases that ended
	// Group and GroupMax: at most GroupMax slots of the node's pools in Group are up at once (plugin.PoolSpec).
	Group    string `json:"group,omitempty"`
	GroupMax int    `json:"group_max,omitempty"`
}

// grouped reports whether the pool's devices count against a group limit.
func (p *Pool) grouped() bool { return p != nil && p.GroupMax > 0 && p.Group != "" }

// HealAttempts before a slot is marked broken.
const HealAttempts = 3

// HealBackoff is the wait before a failed heal is retried, times the failures so far (a variable for tests).
var HealBackoff = 30 * time.Second

func (d *Daemon) poolsFile() string { return filepath.Join(d.Paths.Root, "pools.json") }

// initPools asks every registered plugin for its pools and restores slot states from disk. Slots that were busy
// with a job that is no longer running, or healing with no heal job left, become dirty: nobody knows their state.
func (d *Daemon) initPools() {
	saved := map[string]*Pool{}
	_ = store.ReadJSON(d.poolsFile(), &saved)
	saved = d.rekeyPools(saved) // keys are relative to the coordinator, which may have changed
	d.savedPools = saved
	d.pools = map[string]*Pool{}
	for key, p := range saved { // pools of other nodes come back as those nodes report; until then, as they were
		if p.Node != "" && p.Node != d.NodeID {
			if p.Name == "" {
				p.Name, _, _ = strings.Cut(key, "@")
			}
			d.pools[key] = p
		}
	}
	for _, name := range plugin.Names() {
		if d.Config.NoLocalNode {
			break // no node here: the pools of this machine's plugins are nobody's
		}
		p, _ := plugin.Get(name)
		specs, err := p.Pools(d.Config.Plugins[name])
		if err != nil {
			d.Logf("plugin %s: pools: %v", name, err)
			continue
		}
		for _, spec := range specs {
			if other := d.pools[spec.Name]; other != nil {
				d.Logf("plugin %s: pool %q is already provided by plugin %s; ignored", name, spec.Name, other.Plugin)
				continue
			}
			pool := &Pool{Plugin: name, Node: d.NodeID, Name: spec.Name, Group: spec.Group, GroupMax: spec.GroupMax}
			if len(spec.IDs) == spec.Size {
				pool.IDs = spec.IDs
			}
			old := saved[spec.Name]
			if old != nil {
				pool.Recent = old.Recent
			}
			for i := 0; i < spec.Size; i++ {
				sl := &Slot{State: plugin.SlotReady}
				if old != nil && i < len(old.Slots) && old.Slots[i] != nil {
					sl = old.Slots[i]
					if pool.grouped() && !old.grouped() {
						// Saved before the pool had a limit: nobody tracked which devices are up, so count them
						// all as up. Parking one that is down costs a moment; overrunning the limit costs memory.
						sl.Up = true
					}
				}
				pool.Slots = append(pool.Slots, sl)
			}
			d.pools[spec.Name] = pool
		}
	}
	for name, pool := range d.pools {
		for i, sl := range pool.Slots {
			j := d.jobs[sl.Job]
			switch sl.State {
			case plugin.SlotBusy, plugin.SlotHeal:
				if sl.Lease != nil && sl.State == plugin.SlotBusy {
					continue // an agent's lease: it lapses on its own clock if the holder went quiet
				}
				sl.Lease = nil
				if j == nil || !j.State.Active() {
					sl.State, sl.Job = plugin.SlotDirty, ""
				}
			}
			if sl.State == plugin.SlotDirty {
				d.enqueueHealLocked(model.SlotRef{Pool: name, Index: i + 1})
			}
		}
	}
	d.savePoolsLocked()
}

// poolKey is the key of a node's pool: the bare name on the coordinator's own node, name@node elsewhere.
func (d *Daemon) poolKey(node, name string) string {
	if node == "" || node == d.NodeID {
		return name
	}
	return name + "@" + node
}

// syncNodePoolsLocked takes the pools a node reports: new ones are created (with their saved slot states), changed
// sizes are applied, and slots keep their state.
func (d *Daemon) syncNodePoolsLocked(node string, pools []NodePool) {
	if node == d.NodeID {
		return // this machine's pools come from the daemon's own plugins
	}
	changed := false
	for _, np := range pools {
		key := d.poolKey(node, np.Name)
		p := d.pools[key]
		if p == nil {
			p = d.savedPools[key]
			if p == nil {
				p = &Pool{}
			}
			p.Plugin, p.Node, p.Name = np.Plugin, node, np.Name
			d.pools[key] = p
			changed = true
		}
		if len(np.IDs) == np.Size {
			p.IDs = np.IDs
		}
		if p.Group != np.Group || p.GroupMax != np.GroupMax {
			if np.GroupMax > 0 && !p.grouped() {
				for _, sl := range p.Slots {
					sl.Up = true // as in initPools: unknown counts as up
				}
			}
			p.Group, p.GroupMax = np.Group, np.GroupMax
			changed = true
		}
		for len(p.Slots) < np.Size {
			p.Slots = append(p.Slots, &Slot{State: plugin.SlotReady})
			changed = true
		}
		if len(p.Slots) > np.Size {
			p.Slots = p.Slots[:np.Size]
			changed = true
		}
	}
	if changed {
		d.savePoolsLocked()
	}
}

// poolsNamed lists the keys of the pools with a name, on any node.
func (d *Daemon) poolsNamed(name string) []string {
	var out []string
	for key, p := range d.pools {
		if p.Name == name || (p.Name == "" && key == name) {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

func (d *Daemon) savePoolsLocked() {
	if len(d.pools) == 0 {
		return
	}
	if err := store.WriteJSON(d.poolsFile(), d.pools); err != nil {
		d.Logf("save pools: %v", err)
	}
}

func (d *Daemon) slot(ref model.SlotRef) *Slot {
	p := d.pools[ref.Pool]
	if p == nil || ref.Index < 1 || ref.Index > len(p.Slots) {
		return nil
	}
	return p.Slots[ref.Index-1]
}

// prepare runs a plugin job's Prepare and folds its answer into the request.
func (d *Daemon) prepare(r model.Request) (model.Request, error) {
	return PreparePlugin(r, d.Config.Plugins[r.Plugin])
}

// PreparePlugin runs a plugin job's Prepare and folds its answer into the request. It needs no daemon: the
// submitting machine runs it when the coordinator is elsewhere.
func PreparePlugin(r model.Request, cfg json.RawMessage) (model.Request, error) {
	p, ok := plugin.Get(r.Plugin)
	if !ok {
		return r, fmt.Errorf("unknown plugin %q (available: %v)", r.Plugin, plugin.Names())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	prep, err := p.Prepare(ctx, plugin.PrepareRequest{Cwd: r.Cwd, Args: r.Args, Config: cfg})
	if err != nil {
		return r, err
	}
	if prep.Args != nil {
		r.Args = prep.Args
	}
	if len(prep.Resources) > 0 {
		if r.Resources == nil {
			r.Resources = map[string]int{}
		}
		for k, v := range prep.Resources {
			if r.Resources[k] < v {
				r.Resources[k] = v
			}
		}
	}
	for _, l := range prep.Locks {
		r.Locks = append(r.Locks, model.Lock{Name: l.Name, Mode: model.LockMode(l.Mode)})
	}
	if prep.Weight > 0 && r.Weight <= 1 {
		r.Weight = prep.Weight
	}
	if prep.Key != "" && r.Key == "" {
		r.Key = prep.Key
	}
	if prep.TimeoutSec > 0 && r.TimeoutSec == 0 {
		r.TimeoutSec = prep.TimeoutSec
	}
	if prep.OS != "" && r.OS == "" {
		r.OS = prep.OS
	}
	for _, n := range prep.Needs {
		if !contains(r.Needs, n) {
			r.Needs = append(r.Needs, n)
		}
	}
	return r, nil
}

// checkResources validates a request's resources against the pools.
func (d *Daemon) checkResourcesLocked(r model.Request) error {
	for name, n := range r.Resources {
		if len(d.poolsNamed(name)) == 0 && r.HealSlot == nil {
			return fmt.Errorf("no resource pool %q on any node (daleq pools lists them)", name)
		}
		if n < 1 {
			return fmt.Errorf("resource %s: count must be at least 1", name)
		}
	}
	return nil
}

// usableLocked counts the slots of a pool that can still serve a job: all but broken ones.
func (d *Daemon) usableLocked(name string) int {
	n := 0
	if p := d.pools[name]; p != nil {
		for _, sl := range p.Slots {
			if sl.State != plugin.SlotBroken {
				n++
			}
		}
	}
	return n
}

// slotID is a slot's external id if its plugin names slots, else its index.
func (d *Daemon) slotID(ref model.SlotRef) string {
	if p := d.pools[ref.Pool]; p != nil && ref.Index >= 1 && ref.Index <= len(p.IDs) {
		return p.IDs[ref.Index-1]
	}
	return strconv.Itoa(ref.Index)
}

// SlotEnvVar is the variable a job finds its slots of a pool in, e.g. DALEQ_SLOT_SIM.
func SlotEnvVar(pool string) string {
	return "DALEQ_SLOT_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(pool))
}

// slotEnvLocked names a job's leased slots per pool, comma-separated: DALEQ_SLOT_SIM=4F1C…,9A02….
func (d *Daemon) slotEnvLocked(refs []model.SlotRef) map[string]string {
	env := map[string]string{}
	for _, ref := range refs {
		name := ref.Pool
		if p := d.pools[ref.Pool]; p != nil && p.Name != "" {
			name = p.Name
		}
		k := SlotEnvVar(name)
		if env[k] != "" {
			env[k] += ","
		}
		env[k] += d.slotID(ref)
	}
	return env
}

// freeSlotsLocked returns the ready slots of a pool, lowest first. In a pool with a group limit only slots that
// are up count: a job or lease gets a device that is booted, and warmPoolsLocked brings more up on demand.
func (d *Daemon) freeSlotsLocked(name string) []model.SlotRef {
	var out []model.SlotRef
	if p := d.pools[name]; p != nil {
		for i, sl := range p.Slots {
			if sl.State == plugin.SlotReady && (sl.Up || !p.grouped()) {
				out = append(out, model.SlotRef{Pool: name, Index: i + 1})
			}
		}
	}
	return out
}

// resourcesFreeLocked reports whether the job's resources are available on a node, ignoring reserved pools.
func (d *Daemon) resourcesFreeLocked(r model.Request, node string, reserved map[string]bool) bool {
	for name, n := range r.Resources {
		key := d.poolKey(node, name)
		if reserved[key] || len(d.freeSlotsLocked(key)) < n {
			return false
		}
	}
	return true
}

// leaseLocked gives a job the slots it needs from the pools of the node it runs on.
func (d *Daemon) leaseLocked(j *model.Job, node string) {
	names := make([]string, 0, len(j.Request.Resources))
	for name := range j.Request.Resources {
		names = append(names, name)
	}
	sort.Strings(names)
	j.Slots = nil
	for _, name := range names {
		free := d.freeSlotsLocked(d.poolKey(node, name))
		for _, ref := range free[:j.Request.Resources[name]] {
			sl := d.slot(ref)
			sl.State, sl.Job = plugin.SlotBusy, j.ID
			j.Slots = append(j.Slots, ref)
		}
	}
	d.savePoolsLocked()
}

// releaseLocked hands a finished job's slots back: clean after a normal outcome, dirty (to be healed) after a
// timeout, an idle kill, a cancel mid-run, an orphaned run or an infrastructure error.
func (d *Daemon) releaseLocked(j *model.Job, state model.State) {
	if h := j.Request.HealSlot; h != nil {
		sl := d.slot(*h)
		if sl == nil {
			return
		}
		if state == model.Succeeded {
			if p := d.pools[h.Pool]; p.grouped() {
				sl.Up = sl.HealMode != string(plugin.SlotPark)
			}
			sl.State, sl.Job, sl.Failures, sl.Note, sl.HealMode = plugin.SlotReady, "", 0, "", ""
		} else {
			sl.Failures++
			sl.Job, sl.Note = "", j.KillReason
			if sl.Failures >= HealAttempts {
				sl.State, sl.HealMode = plugin.SlotBroken, ""
				d.Logf("slot %s broken after %d failed heals: %s", h, sl.Failures, j.KillReason)
			} else {
				sl.State = plugin.SlotDirty
				d.enqueueHealLocked(*h)
			}
		}
		d.savePoolsLocked()
		return
	}
	if len(j.Slots) == 0 {
		return
	}
	dirty := state == model.TimedOut || state == model.IdleKilled || state == model.Orphaned || state == model.Cancelled
	if len(j.Result) > 0 {
		var r plugin.Result
		if json.Unmarshal(j.Result, &r) == nil && r.DirtiesSlot() {
			dirty = true
		}
	}
	for _, ref := range j.Slots {
		sl := d.slot(ref)
		if sl == nil || sl.Job != j.ID {
			continue
		}
		if dirty {
			sl.State, sl.Job, sl.HealMode = plugin.SlotDirty, "", ""
			d.enqueueHealLocked(ref)
		} else {
			sl.State, sl.Job = plugin.SlotReady, ""
		}
	}
	d.savePoolsLocked()
}

// enqueueHealLocked queues a heal job for a dirty slot (ahead of other work).
func (d *Daemon) enqueueHealLocked(ref model.SlotRef) {
	sl := d.slot(ref)
	pool := d.pools[ref.Pool]
	if sl == nil || pool == nil || sl.State != plugin.SlotDirty {
		return
	}
	now := d.Now()
	d.seq++
	idle := model.DefaultIdleTimeoutSec
	var notBefore *time.Time
	if sl.Failures > 0 { // a retry: give whatever broke a moment to clear
		t := now.UTC().Add(time.Duration(sl.Failures) * HealBackoff)
		notBefore = &t
	}
	what := "heal"
	switch plugin.HealMode(sl.HealMode) {
	case plugin.SlotWarm:
		what = "bring up"
	case plugin.SlotPark:
		what = "park"
	}
	r := model.Request{Schema: model.SchemaVersion, Cmd: "[" + what + " " + ref.String() + "]", Cwd: d.Paths.Root, Kind: model.IO,
		Node: pool.Node, Origin: pool.Node,
		Weight: 1, Priority: 1000, Label: what + " " + ref.String(), Plugin: pool.Plugin, HealSlot: &ref, HealMode: sl.HealMode,
		TimeoutSec: 1800, IdleTimeoutSec: &idle, NotBefore: notBefore}
	j := &model.Job{Schema: model.SchemaVersion, ID: newID(now), Seq: d.seq, Request: r, State: model.Queued, SubmittedAt: now.UTC()}
	if notBefore != nil {
		j.AddEvent(now, "%s %s queued, retry %d not before %s", what, ref, sl.Failures, notBefore.Format(time.RFC3339))
	} else {
		j.AddEvent(now, "%s %s queued", what, ref)
	}
	if err := os.MkdirAll(d.Paths.JobDir(j.ID), 0o700); err != nil {
		d.Logf("heal %s: %v", ref, err)
		return
	}
	sl.State, sl.Job = plugin.SlotHeal, j.ID
	d.jobs[j.ID] = j
	d.saveLocked(j)
}

// Pools returns the pools and their slots.
func (d *Daemon) Pools() map[string]Pool {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]Pool{}
	for name, p := range d.pools {
		now := d.Now().UTC()
		cp := Pool{Plugin: p.Plugin, IDs: p.IDs, Group: p.Group, GroupMax: p.GroupMax}
		for _, s := range p.Slots {
			c := *s
			if s.Lease != nil {
				l := s.Lease.view(now)
				c.Lease = &l
			}
			cp.Slots = append(cp.Slots, &c)
		}
		for _, l := range p.Recent {
			v := d.endedViewLocked(l, now)
			cp.Recent = append(cp.Recent, &v)
		}
		out[name] = cp
	}
	return out
}

// ResetSlot sends a slot back to healing, e.g. a broken one after someone fixed what broke it. ref is POOL/N or
// POOL/ID.
func (d *Daemon) ResetSlot(ref string) (map[string]Pool, error) {
	name, id, ok := strings.Cut(ref, "/")
	d.mu.Lock()
	p := d.pools[name]
	if !ok || p == nil {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: no slot %q (POOL/N or POOL/ID; daleq pools lists them)", ErrBadRequest, ref)
	}
	idx := 0
	for i := range p.Slots {
		if strconv.Itoa(i+1) == id || (i < len(p.IDs) && p.IDs[i] == id) {
			idx = i + 1
		}
	}
	if idx == 0 {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: pool %s has no slot %q", ErrBadRequest, name, id)
	}
	sref := model.SlotRef{Pool: name, Index: idx}
	sl := d.slot(sref)
	if sl.Lease != nil {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: slot %s is leased by %s (lease %s; daleq release %s)", ErrBadRequest, sref, orUnknown(sl.Lease.Holder), sl.Lease.ID, sl.Lease.ID)
	}
	switch sl.State {
	case plugin.SlotBusy, plugin.SlotHeal:
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: slot %s is %s (job %s)", ErrBadRequest, sref, sl.State, sl.Job)
	}
	sl.State, sl.Job, sl.Failures, sl.Note, sl.HealMode = plugin.SlotDirty, "", 0, "reset", ""
	if p.grouped() {
		sl.Up = true // a repair brings the device up
	}
	d.enqueueHealLocked(sref)
	d.savePoolsLocked()
	d.scheduleLocked()
	d.notifyLocked()
	d.mu.Unlock()
	return d.Pools(), nil
}
