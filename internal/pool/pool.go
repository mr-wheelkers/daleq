// Package pool keeps resource pools: named sets of slots (simulators, emulators, VMs) that jobs lease while
// they run. A slot is ready, busy (leased by a job), dirty (needs healing before reuse), healing, or broken (healing
// failed repeatedly; a person has to look). A Provider owns a pool's domain logic: which slots exist and how to heal
// one. Set is the bookkeeping; it is not safe for concurrent use (the daemon holds its lock around every call).
package pool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// State of a slot.
type State string

const (
	Ready   State = "ready"
	Busy    State = "busy"
	Dirty   State = "dirty"
	Healing State = "healing"
	Broken  State = "broken"
)

// Slot is one leasable resource.
type Slot struct {
	Pool         string     `json:"pool"`
	ID           string     `json:"id"`
	State        State      `json:"state"`
	Job          string     `json:"job,omitempty"` // the leaseholder, while busy
	Since        time.Time  `json:"since"`
	HealFailures int        `json:"heal_failures,omitempty"`
	LastError    string     `json:"last_error,omitempty"`
	RetryAt      *time.Time `json:"retry_at,omitempty"` // a dirty slot whose heal failed is retried after this
}

// Provider is a pool's domain logic. Compiled-in plugins (iOS simulators, Android emulators, QEMU VMs) implement
// it; CommandProvider covers pools described in config.json.
type Provider interface {
	// Provision makes sure the pool's slots exist and returns their ids.
	Provision(ctx context.Context) ([]string, error)
	// Heal returns a slot to a clean state (reboot, erase, reclone…), writing progress to log.
	Heal(ctx context.Context, slot string, log io.Writer) error
	// HealTimeout bounds one Heal call.
	HealTimeout() time.Duration
	// Doctor reports problems with the pool's setup, in one line each.
	Doctor(ctx context.Context) []string
}

// MaxHealFailures in a row mark a slot broken.
const MaxHealFailures = 3

// HealBackoff is the wait before retrying a failed heal, times the failures so far (a variable for tests).
var HealBackoff = 30 * time.Second

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// ValidName reports whether a pool name is usable (it becomes part of an environment variable).
func ValidName(name string) bool { return nameRE.MatchString(name) }

// EnvVar is the variable a job finds its slots of pool in (comma-separated ids), e.g. TASKD_SLOT_SIM.
func EnvVar(pool string) string {
	return "TASKD_SLOT_" + strings.ToUpper(strings.ReplaceAll(pool, "-", "_"))
}

// Set holds the slots of every pool.
type Set struct {
	Slots []*Slot `json:"slots"`
}

func (s *Set) find(pool, id string) *Slot {
	for _, sl := range s.Slots {
		if sl.Pool == pool && sl.ID == id {
			return sl
		}
	}
	return nil
}

func (s *Set) set(sl *Slot, st State, now time.Time) {
	sl.State, sl.Since = st, now.UTC()
}

// Sync makes pool's slots match ids: new ones arrive ready, missing ones are dropped unless a job holds them
// (they go when released).
func (s *Set) Sync(pool string, ids []string, now time.Time) {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
		if s.find(pool, id) == nil {
			s.Slots = append(s.Slots, &Slot{Pool: pool, ID: id, State: Ready, Since: now.UTC()})
		}
	}
	kept := s.Slots[:0]
	for _, sl := range s.Slots {
		if sl.Pool != pool || want[sl.ID] || sl.State == Busy {
			kept = append(kept, sl)
		}
	}
	s.Slots = kept
	s.sort()
}

// Drop removes every slot of pools not in keep, except busy ones.
func (s *Set) Drop(keep map[string]bool) {
	kept := s.Slots[:0]
	for _, sl := range s.Slots {
		if keep[sl.Pool] || sl.State == Busy {
			kept = append(kept, sl)
		}
	}
	s.Slots = kept
}

func (s *Set) sort() {
	sort.Slice(s.Slots, func(a, b int) bool {
		if s.Slots[a].Pool != s.Slots[b].Pool {
			return s.Slots[a].Pool < s.Slots[b].Pool
		}
		return s.Slots[a].ID < s.Slots[b].ID
	})
}

// Size is how many slots pool has that could ever serve a job (all but broken ones).
func (s *Set) Size(pool string) int {
	n := 0
	for _, sl := range s.Slots {
		if sl.Pool == pool && sl.State != Broken {
			n++
		}
	}
	return n
}

// Free counts ready slots per pool.
func (s *Set) Free() map[string]int {
	free := map[string]int{}
	for _, sl := range s.Slots {
		if sl.State == Ready {
			free[sl.Pool]++
		}
	}
	return free
}

// Lease gives job n ready slots of pool, or nothing if there are fewer.
func (s *Set) Lease(pool string, n int, job string, now time.Time) []string {
	var got []*Slot
	for _, sl := range s.Slots {
		if len(got) < n && sl.Pool == pool && sl.State == Ready {
			got = append(got, sl)
		}
	}
	if len(got) < n {
		return nil
	}
	ids := make([]string, len(got))
	for i, sl := range got {
		s.set(sl, Busy, now)
		sl.Job = job
		ids[i] = sl.ID
	}
	return ids
}

// Release returns job's slots: ready after a clean run, dirty when the run may have left them in a bad state.
func (s *Set) Release(job string, dirty bool, now time.Time) {
	for _, sl := range s.Slots {
		if sl.State == Busy && sl.Job == job {
			sl.Job = ""
			if dirty {
				s.set(sl, Dirty, now)
			} else {
				s.set(sl, Ready, now)
			}
		}
	}
}

// Recover fixes the set after a daemon restart: a heal in flight was lost and must run again, and a slot leased
// by a job that is no longer active is released as dirty (nobody knows how that job left it).
func (s *Set) Recover(active func(job string) bool, now time.Time) {
	for _, sl := range s.Slots {
		switch {
		case sl.State == Healing:
			s.set(sl, Dirty, now)
		case sl.State == Busy && !active(sl.Job):
			sl.Job = ""
			s.set(sl, Dirty, now)
		}
	}
}

// DueHeals marks the dirty slots due for healing as healing and returns them.
func (s *Set) DueHeals(now time.Time) []Slot {
	var due []Slot
	for _, sl := range s.Slots {
		if sl.State == Dirty && (sl.RetryAt == nil || !now.Before(*sl.RetryAt)) {
			s.set(sl, Healing, now)
			sl.RetryAt = nil
			due = append(due, *sl)
		}
	}
	return due
}

// HealDone records a heal's outcome. A failure sends the slot back to dirty with a backoff; MaxHealFailures in a
// row make it broken.
func (s *Set) HealDone(pool, id string, err error, now time.Time) {
	sl := s.find(pool, id)
	if sl == nil || sl.State != Healing {
		return
	}
	if err == nil {
		sl.HealFailures, sl.LastError = 0, ""
		s.set(sl, Ready, now)
		return
	}
	sl.HealFailures++
	sl.LastError = err.Error()
	if sl.HealFailures >= MaxHealFailures {
		s.set(sl, Broken, now)
		return
	}
	retry := now.UTC().Add(time.Duration(sl.HealFailures) * HealBackoff)
	sl.RetryAt = &retry
	s.set(sl, Dirty, now)
}

// Reset sends a slot back to healing from any state but busy (e.g. after someone fixed a broken one).
func (s *Set) Reset(pool, id string, now time.Time) error {
	sl := s.find(pool, id)
	if sl == nil {
		return fmt.Errorf("no slot %s/%s", pool, id)
	}
	if sl.State == Busy {
		return fmt.Errorf("slot %s/%s is leased by %s", pool, id, sl.Job)
	}
	sl.HealFailures, sl.LastError, sl.RetryAt = 0, "", nil
	s.set(sl, Dirty, now)
	return nil
}

// Snapshot copies the slots, for views.
func (s *Set) Snapshot() []Slot {
	out := make([]Slot, len(s.Slots))
	for i, sl := range s.Slots {
		out[i] = *sl
	}
	return out
}

// ErrNoPool is returned for a request naming a pool that does not exist.
var ErrNoPool = errors.New("no such pool")

// Heal runs p.Heal for slot within the provider's timeout, logging to logPath (replaced on each heal).
func Heal(p Provider, slot, logPath string) error {
	f, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer f.Close()
	timeout := p.HealTimeout()
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	fmt.Fprintf(f, "[taskd %s] healing %s\n", time.Now().UTC().Format(time.RFC3339), slot)
	err = p.Heal(ctx, slot, f)
	if ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("heal timed out after %s", timeout)
	}
	result := "healed"
	if err != nil {
		result = "heal failed: " + err.Error()
	}
	fmt.Fprintf(f, "[taskd %s] %s\n", time.Now().UTC().Format(time.RFC3339), result)
	return err
}
