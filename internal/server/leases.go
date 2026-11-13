package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
)

// Agent-held leases: an agent takes a pool slot for itself (screenshots, poking at a UI) instead of through a
// job. The holder's calls renew the lease. Quiet past its TTL, a queued job that needs the pool may reclaim it;
// quiet past its lapse time, or held past its maximum, it ends on its own. However it ends, the slot is dirty
// and the plugin's heal runs before anyone uses it again. Leases live on their slot in pools.json, so they
// survive daemon restarts.

// Lease is a slot held by an agent. The *Sec timings are per lease (from the request, capped by the config).
type Lease struct {
	ID         string    `json:"id"`
	Pool       string    `json:"pool"`
	Slot       int       `json:"slot"`    // index in the pool, from 1
	SlotID     string    `json:"slot_id"` // the device id, as a job would find it in EnvVar
	EnvVar     string    `json:"env_var"` // DALEQ_SLOT_<POOL>
	Holder     string    `json:"holder,omitempty"`
	Note       string    `json:"note,omitempty"`
	AcquiredAt time.Time `json:"acquired_at"`
	RenewedAt  time.Time `json:"renewed_at"` // the holder's last call
	Renewals   int       `json:"renewals"`
	ActiveSec  float64   `json:"active_sec"` // time within ttl_sec of a holder call
	TTLSec     float64   `json:"ttl_sec"`    // quiet this long: a queued job may reclaim it
	LapseSec   float64   `json:"lapse_sec"`  // quiet this long: it ends
	MaxSec     float64   `json:"max_sec"`    // held this long: it ends, renewed or not

	EndedAt *time.Time `json:"ended_at,omitempty"`
	End     string     `json:"end,omitempty"` // why it ended: released, lapsed, expired, reclaimed by job …

	// Filled in for views, as of the answer.
	HeldSec   float64    `json:"held_sec,omitempty"`
	IdleSec   float64    `json:"idle_sec,omitempty"`
	EndsAt    *time.Time `json:"ends_at,omitempty"` // when it lapses unless renewed (or reaches max_sec)
	Reclaim   bool       `json:"reclaimable,omitempty"`
	SlotState string     `json:"slot_state,omitempty"` // for an ended lease: the slot now (dirty, healing, ready…)
}

// LeaseRequest asks for a slot of a pool.
type LeaseRequest struct {
	Pool     string  `json:"pool"`
	Holder   string  `json:"holder,omitempty"` // the agent's session id, for metering and display
	Note     string  `json:"note,omitempty"`
	TTLSec   float64 `json:"ttl_sec,omitempty"`
	LapseSec float64 `json:"lapse_sec,omitempty"`
	MaxSec   float64 `json:"max_sec,omitempty"`
	Origin   string  `json:"-"` // the node asking (set by the coordinator, never by the client): leases are same-machine only
}

// ErrBusy is returned when no slot of a pool is free for a lease.
var ErrBusy = errors.New("no free slot")

// recentLeases is how many ended leases each pool keeps for display.
const recentLeases = 5

func (l *Lease) idle(now time.Time) time.Duration { return now.Sub(l.RenewedAt) }

func (l *Lease) ttl() time.Duration   { return secs(l.TTLSec) }
func (l *Lease) lapse() time.Duration { return secs(l.LapseSec) }
func (l *Lease) max() time.Duration   { return secs(l.MaxSec) }

func secs(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// meter adds the time since the holder's last call to the active time, up to the TTL.
func (l *Lease) meter(now time.Time) {
	if gap := min(l.idle(now), l.ttl()); gap > 0 {
		l.ActiveSec += gap.Seconds()
	}
	l.RenewedAt = now
}

// endsAt is when the lease ends if nobody calls again.
func (l *Lease) endsAt() time.Time {
	t := l.RenewedAt.Add(l.lapse())
	if m := l.AcquiredAt.Add(l.max()); m.Before(t) {
		t = m
	}
	return t
}

// view is a copy with the timings as of now.
func (l *Lease) view(now time.Time) Lease {
	v := *l
	end := now
	if l.EndedAt != nil {
		end = *l.EndedAt
	} else {
		if tail := min(l.idle(now), l.ttl()); tail > 0 { // the stretch since the last call counts, up to the TTL
			v.ActiveSec += tail.Seconds()
		}
		v.IdleSec = round1(l.idle(now).Seconds())
		e := l.endsAt().UTC()
		v.EndsAt = &e
		v.Reclaim = l.idle(now) >= l.ttl()
	}
	v.HeldSec = round1(end.Sub(l.AcquiredAt).Seconds())
	v.ActiveSec = round1(v.ActiveSec)
	return v
}

func round1(f float64) float64 { return float64(int64(f*10+0.5)) / 10 }

func newLeaseID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "lease-" + hex.EncodeToString(b)
}

// leaseLimits applies the config's defaults and caps to a request.
func (d *Daemon) leaseLimits(r LeaseRequest) (ttl, lapse, max float64) {
	ttl, lapse, max = r.TTLSec, r.LapseSec, r.MaxSec
	if ttl <= 0 || ttl > float64(d.Config.LeaseTTLSec) {
		ttl = float64(d.Config.LeaseTTLSec)
	}
	if lapse <= 0 || lapse > float64(d.Config.LeaseLapseSec) {
		lapse = float64(d.Config.LeaseLapseSec)
	}
	if max <= 0 || max > float64(d.Config.LeaseMaxSec) {
		max = float64(d.Config.LeaseMaxSec)
	}
	if lapse < ttl {
		lapse = ttl
	}
	return
}

// findLeaseLocked returns the slot holding a live lease, or nil.
func (d *Daemon) findLeaseLocked(id string) (model.SlotRef, *Slot) {
	for name, p := range d.pools {
		for i, sl := range p.Slots {
			if sl.Lease != nil && sl.Lease.ID == id {
				return model.SlotRef{Pool: name, Index: i + 1}, sl
			}
		}
	}
	return model.SlotRef{}, nil
}

// endedLeaseLocked finds a lease that has already ended, for a useful answer to a late renew or release.
func (d *Daemon) endedLeaseLocked(id string) *Lease {
	for _, p := range d.pools {
		for _, l := range p.Recent {
			if l.ID == id {
				return l
			}
		}
	}
	return nil
}

// AcquireLease leases a free slot of a pool to an agent, waiting up to maxWait (at most MaxWait) for one.
func (d *Daemon) AcquireLease(r LeaseRequest, maxWait time.Duration) (Lease, error) {
	if maxWait > MaxWait {
		maxWait = MaxWait
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	origin := r.Origin
	if origin == "" {
		origin = d.NodeID
	}
	waitingOn := ""
	defer func() {
		if waitingOn != "" {
			d.mu.Lock()
			if d.leaseWaits[waitingOn]--; d.leaseWaits[waitingOn] <= 0 {
				delete(d.leaseWaits, waitingOn)
			}
			d.mu.Unlock()
		}
	}()
	for {
		d.mu.Lock()
		// An agent leases a device on its own machine: the pool of that name on the asking node.
		key := r.Pool
		if !strings.Contains(key, "@") {
			key = d.poolKey(origin, r.Pool)
		}
		p := d.pools[key]
		if p != nil && p.Node != "" && p.Node != origin {
			d.mu.Unlock()
			return Lease{}, fmt.Errorf("%w: pool %s is on %s; leases are for devices on the agent's own machine (%s)", ErrBadRequest, key, p.Node, origin)
		}
		if p == nil {
			names := make([]string, 0, len(d.pools))
			for n, q := range d.pools {
				if q.Node == "" || q.Node == origin {
					names = append(names, n)
				}
			}
			sort.Strings(names)
			d.mu.Unlock()
			return Lease{}, fmt.Errorf("%w: no resource pool %q on %s (pools here: %s)", ErrBadRequest, r.Pool, origin, strings.Join(names, ", "))
		}
		if d.usableLocked(key) == 0 {
			d.mu.Unlock()
			return Lease{}, fmt.Errorf("%w: pool %s has no usable slot (daleq doctor; daleq pools reset)", ErrBadRequest, key)
		}
		if waitingOn != key {
			if waitingOn != "" {
				d.leaseWaits[waitingOn]--
			}
			if d.leaseWaits == nil {
				d.leaseWaits = map[string]int{}
			}
			d.leaseWaits[key]++ // a group-limited pool brings a device up for us
			waitingOn = key
		}
		d.scheduleLocked() // queued jobs get first pick of what is free
		if free := d.freeSlotsLocked(key); len(free) > 0 && !d.poolStarvedLocked(key) {
			l := d.leaseSlotLocked(free[0], r)
			d.mu.Unlock()
			return l, nil
		}
		ch := d.changed
		d.mu.Unlock()
		select {
		case <-ch:
		case <-timer.C:
			key := r.Pool
			if !strings.Contains(key, "@") {
				d.mu.Lock()
				key = d.poolKey(origin, r.Pool)
				d.mu.Unlock()
			}
			return Lease{}, fmt.Errorf("%w in pool %s: %s", ErrBusy, key, d.poolBusyNote(key))
		}
	}
}

// poolStarvedLocked reports whether a queued job has waited past StarvationMin for slots of the pool: the
// scheduler is gathering them for it, and a lease must not take them.
func (d *Daemon) poolStarvedLocked(key string) bool {
	now := d.Now()
	name := key
	if p := d.pools[key]; p != nil && p.Name != "" {
		name = p.Name
	}
	for _, j := range d.jobs {
		if j.State == model.Queued && j.Request.Resources[name] > 0 &&
			now.Sub(j.SubmittedAt) >= time.Duration(d.Config.StarvationMin)*time.Minute {
			return true
		}
	}
	return false
}

// poolBusyNote says what the slots of a pool are doing, for a refused lease.
func (d *Daemon) poolBusyNote(name string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var parts []string
	for i, sl := range d.pools[name].Slots {
		s := fmt.Sprintf("%d %s", i+1, sl.State)
		switch {
		case sl.Lease != nil:
			s += " (leased by " + orUnknown(sl.Lease.Holder) + ")"
		case sl.Job != "":
			s += " (job " + sl.Job + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ") + "; try again later, or pass a longer wait"
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown holder"
	}
	return s
}

func (d *Daemon) leaseSlotLocked(ref model.SlotRef, r LeaseRequest) Lease {
	now := d.Now().UTC()
	ttl, lapse, max := d.leaseLimits(r)
	l := &Lease{ID: newLeaseID(), Pool: ref.Pool, Slot: ref.Index, SlotID: d.slotID(ref), EnvVar: SlotEnvVar(ref.Pool),
		Holder: r.Holder, Note: r.Note, AcquiredAt: now, RenewedAt: now, TTLSec: ttl, LapseSec: lapse, MaxSec: max}
	sl := d.slot(ref)
	sl.State, sl.Job, sl.Lease = plugin.SlotBusy, "", l
	d.Logf("lease %s: %s to %s", l.ID, ref, orUnknown(l.Holder))
	d.savePoolsLocked()
	d.notifyLocked()
	return l.view(now)
}

// RenewLeases renews leases by id. Unknown or ended leases are an error that says what became of them.
func (d *Daemon) RenewLeases(ids []string) ([]Lease, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.Now().UTC()
	var out []Lease
	var gone []string
	for _, id := range ids {
		_, sl := d.findLeaseLocked(id)
		if sl == nil {
			gone = append(gone, d.goneNoteLocked(id))
			continue
		}
		sl.Lease.meter(now)
		sl.Lease.Renewals++
		out = append(out, sl.Lease.view(now))
	}
	d.savePoolsLocked()
	if len(gone) > 0 {
		return out, fmt.Errorf("%w: %s", ErrNotFound, strings.Join(gone, "; "))
	}
	return out, nil
}

// touchLeases renews leases carried along by any call; ids that are not live are ignored.
func (d *Daemon) touchLeases(ids []string) {
	if len(ids) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.Now().UTC()
	changed := false
	for _, id := range ids {
		if _, sl := d.findLeaseLocked(id); sl != nil {
			sl.Lease.meter(now)
			sl.Lease.Renewals++
			changed = true
		}
	}
	if changed {
		d.savePoolsLocked()
	}
}

func (d *Daemon) goneNoteLocked(id string) string {
	if l := d.endedLeaseLocked(id); l != nil {
		return fmt.Sprintf("lease %s ended (%s); lease the pool again", id, l.End)
	}
	return fmt.Sprintf("no lease %s", id)
}

// ReleaseLease ends a lease. The slot is healed before its next use.
func (d *Daemon) ReleaseLease(id string) (Lease, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.Now().UTC()
	ref, sl := d.findLeaseLocked(id)
	if sl == nil {
		if l := d.endedLeaseLocked(id); l != nil {
			return d.endedViewLocked(l, now), nil // releasing twice is harmless
		}
		return Lease{}, fmt.Errorf("%w: no lease %s", ErrNotFound, id)
	}
	sl.Lease.meter(now)
	l := d.endLeaseLocked(ref, now, "released")
	d.scheduleLocked()
	return l, nil
}

func (d *Daemon) endedViewLocked(l *Lease, now time.Time) Lease {
	v := l.view(now)
	if sl := d.slot(model.SlotRef{Pool: l.Pool, Index: l.Slot}); sl != nil {
		v.SlotState = string(sl.State)
	}
	return v
}

// endLeaseLocked ends the lease on a slot, marks the slot dirty and queues its heal.
func (d *Daemon) endLeaseLocked(ref model.SlotRef, now time.Time, why string) Lease {
	sl := d.slot(ref)
	l := sl.Lease
	if tail := min(l.idle(now), l.ttl()); tail > 0 { // the active stretch after the holder's last call
		l.ActiveSec += tail.Seconds()
	}
	t := now.UTC()
	l.EndedAt, l.End = &t, why
	d.Logf("lease %s on %s ended: %s (held %s, active %s)", l.ID, ref, why,
		t.Sub(l.AcquiredAt).Round(time.Second), secs(l.ActiveSec).Round(time.Second))
	p := d.pools[ref.Pool]
	p.Recent = append(p.Recent, l)
	if len(p.Recent) > recentLeases {
		p.Recent = p.Recent[len(p.Recent)-recentLeases:]
	}
	sl.Lease, sl.Job = nil, ""
	sl.State, sl.Note, sl.HealMode = plugin.SlotDirty, "lease "+l.ID+" "+why, ""
	d.enqueueHealLocked(ref)
	d.savePoolsLocked()
	d.notifyLocked()
	return d.endedViewLocked(l, now)
}

// lapseAgentLeasesLocked ends leases whose holder went quiet past their lapse time or that hit their maximum.
func (d *Daemon) lapseAgentLeasesLocked(now time.Time) {
	for name, p := range d.pools {
		for i, sl := range p.Slots {
			l := sl.Lease
			if l == nil {
				continue
			}
			ref := model.SlotRef{Pool: name, Index: i + 1}
			switch {
			case now.Sub(l.AcquiredAt) >= l.max():
				d.endLeaseLocked(ref, now, fmt.Sprintf("expired: held the maximum %s", secs(l.MaxSec).Round(time.Second)))
			case l.idle(now) >= l.lapse():
				d.endLeaseLocked(ref, now, fmt.Sprintf("lapsed: holder quiet for %s", l.idle(now).Round(time.Second)))
			}
		}
	}
}

// reclaimLeasesLocked ends leases of the pools a blocked job needs that have been quiet past their TTL, as many
// as the job is short of (counting slots already on their way back: dirty or healing). It reports whether it
// reclaimed anything; the job then starts once the heals are done.
func (d *Daemon) reclaimLeasesLocked(j *model.Job, node string, now time.Time) bool {
	reclaimed := false
	for name, need := range j.Request.Resources {
		p := d.pools[d.poolKey(node, name)]
		if p == nil {
			continue
		}
		coming := 0
		var idle []int
		for i, sl := range p.Slots {
			switch {
			case sl.State == plugin.SlotReady, sl.State == plugin.SlotDirty, sl.State == plugin.SlotHeal:
				coming++
			case sl.Lease != nil && sl.Lease.idle(now) >= sl.Lease.ttl():
				idle = append(idle, i)
			}
		}
		sort.Slice(idle, func(a, b int) bool { // the quietest first
			return p.Slots[idle[a]].Lease.RenewedAt.Before(p.Slots[idle[b]].Lease.RenewedAt)
		})
		for _, i := range idle {
			if coming >= need {
				break
			}
			l := p.Slots[i].Lease
			d.endLeaseLocked(model.SlotRef{Pool: name, Index: i + 1}, now,
				fmt.Sprintf("reclaimed by job %s after %s quiet", j.ID, l.idle(now).Round(time.Second)))
			j.AddEvent(now, "reclaimed lease %s on %s/%d", l.ID, name, i+1)
			coming++
			reclaimed = true
		}
	}
	if reclaimed {
		d.saveLocked(j)
	}
	return reclaimed
}

// Leases lists live leases and the recently ended ones, as of now.
func (d *Daemon) Leases() []Lease {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.Now().UTC()
	var out []Lease
	for _, p := range d.pools {
		for _, sl := range p.Slots {
			if sl.Lease != nil {
				out = append(out, sl.Lease.view(now))
			}
		}
		for _, l := range p.Recent {
			out = append(out, d.endedViewLocked(l, now))
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if (out[a].EndedAt == nil) != (out[b].EndedAt == nil) {
			return out[a].EndedAt == nil
		}
		return out[a].AcquiredAt.After(out[b].AcquiredAt)
	})
	return out
}
