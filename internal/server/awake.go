package server

// Keep awake (notes/KEEP-AWAKE.md): while it has work that ends by itself, a daemon asks the OS not to idle-sleep.
// It never keeps the display on and never fights a closed lid.

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mr-wheelkers/daleq/internal/awake"
	"github.com/mr-wheelkers/daleq/internal/model"
)

// sleepGap is how far the wall clock may run ahead of the monotonic one between two ticks before daleq calls it a
// sleep: the monotonic clock stops while the machine sleeps.
const sleepGap = 30 * time.Second

// awakeState is a daemon's or node's keep-awake bookkeeping. The poll loop ticks it while clients read its status.
type awakeState struct {
	mu        sync.Mutex
	keeper    awake.Keeper
	holding   bool
	holdStart time.Time
	capped    bool
	lastWall  time.Time     // the last tick's wall clock (no monotonic reading)
	lastMono  time.Duration // and its monotonic one, since monoBase
	lastSleep string
}

// monoBase anchors monotonic readings: time.Since(monoBase) stops while the machine sleeps, the wall clock does not.
var monoBase = time.Now()

// CountsForAwake reports whether an active job of this request keeps its machine awake.
func CountsForAwake(r model.Request) bool {
	if r.KeepAwake != nil {
		return *r.KeepAwake
	}
	return FinishedRunReusable(r) && r.HealSlot == nil
}

// awakeJobsLocked lists the jobs that keep the coordinator's machine awake: active ones that count, and queued
// ones daleq will start by itself (not those waiting for a node that is not there).
func (d *Daemon) awakeJobsLocked() []string {
	var ids []string
	for _, j := range d.jobs {
		if !j.State.Active() || !CountsForAwake(j.Request) {
			continue
		}
		if j.State == model.Queued {
			if w := d.waiting[j.ID]; strings.Contains(w, "not reporting") || strings.Contains(w, "has not reported") {
				continue
			}
		}
		ids = append(ids, j.ID)
	}
	sort.Strings(ids)
	return ids
}

func awakeReason(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	shown := ids
	if len(shown) > 3 {
		shown = shown[:3]
	}
	s := fmt.Sprintf("%d job(s): %s", len(ids), strings.Join(shown, ", "))
	if len(ids) > 3 {
		s += ", …"
	}
	return s
}

// tick takes or lets go of the hold for these counting jobs, applies the cap and notices sleeps. Callers run it
// outside the daemon lock: taking a hold may start a process. It returns a sleep it noticed ("" if none) and
// whether the cap was just hit.
func (a *awakeState) tick(h awake.Holder, mode string, maxHours int, ids []string, now time.Time) (slept string, capHit bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	mono, wall := time.Since(monoBase), time.Now().Round(0)
	if !a.lastWall.IsZero() {
		if gap := wall.Sub(a.lastWall) - (mono - a.lastMono); gap > sleepGap {
			slept = gap.Round(time.Second).String()
			a.lastSleep = fmt.Sprintf("slept %s, until %s", slept, wall.Format("Jan 2 15:04"))
		}
	}
	a.lastWall, a.lastMono = wall, mono
	if h == nil {
		return slept, false
	}
	want := mode != "off" && len(ids) > 0
	if len(ids) == 0 {
		a.capped = false
	}
	if want && a.holding && maxHours > 0 && now.Sub(a.holdStart) >= time.Duration(maxHours)*time.Hour {
		a.capped, capHit = true, !a.capped
	}
	if a.capped {
		want = false
	}
	a.keeper.H = h
	_ = a.keeper.Set(want, awakeReason(ids), now) // a failed hold never fails a job; status says why
	held := a.keeper.State().Held
	if held && !a.holding {
		a.holdStart = now
	}
	a.holding = held
	return slept, capHit
}

// status describes the hold for top, doctor and nodes.
func (a *awakeState) status(h awake.Holder, mode string, maxHours int) model.AwakeStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.keeper.State()
	out := model.AwakeStatus{Reason: st.Reason, Error: st.Error, LastSleep: a.lastSleep}
	switch {
	case h == nil || mode == "off":
		out.State = "off"
	case st.Held:
		out.State = "held"
		since := st.Since
		out.Since = &since
		if maxHours > 0 {
			until := since.Add(time.Duration(maxHours) * time.Hour)
			out.Until = &until
		}
	case a.capped:
		out.State = "capped"
	case st.Error != "":
		out.State = "failed"
		if strings.Contains(st.Error, awake.ErrUnsupported.Error()) {
			out.State = "unsupported"
		}
	default:
		out.State = "idle"
	}
	return out
}

func awakeMode(setting string) string {
	if setting == "off" {
		return "off"
	}
	return "auto"
}

// keepAwake runs one keep-awake step for the coordinator: it holds while any counting job is active anywhere in
// the cluster, since a sleeping coordinator stalls them all.
func (d *Daemon) keepAwake() {
	d.mu.Lock()
	ids := d.awakeJobsLocked()
	now := d.Now()
	d.mu.Unlock()
	slept, capHit := d.awake.tick(d.Awake, awakeMode(d.Config.KeepAwake), d.Config.KeepAwakeMaxHours, ids, now)
	if slept == "" && !capHit {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, j := range d.jobs {
		if !j.State.Active() {
			continue
		}
		if slept != "" {
			j.AddEvent(now, "this machine slept %s", slept)
		}
		if capHit {
			j.AddEvent(now, "keep-awake released after %dh (keep_awake_max_hours); the machine may sleep", d.Config.KeepAwakeMaxHours)
		}
		d.saveLocked(j)
	}
	if capHit {
		d.Logf("keep-awake: released after %dh (keep_awake_max_hours)", d.Config.KeepAwakeMaxHours)
	}
	if slept != "" {
		d.Logf("this machine slept %s", slept)
	}
}

// AwakeStatus is the coordinator's keep-awake state.
func (d *Daemon) AwakeStatus() model.AwakeStatus {
	return d.awake.status(d.Awake, awakeMode(d.Config.KeepAwake), d.Config.KeepAwakeMaxHours)
}

// releaseAwake lets go of the hold (the daemon is stopping).
func (d *Daemon) releaseAwake() { _ = d.awake.keeper.Set(false, "", d.Now()) }
