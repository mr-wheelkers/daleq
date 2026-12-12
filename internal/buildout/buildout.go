package buildout

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// record is what daleq knows about one build directory, in <home>/build-output/<hash>.json.
type record struct {
	Root     string    `json:"root"` // symlinks resolved
	LastUsed time.Time `json:"last_used"`
	Jobs     []string  `json:"jobs,omitempty"`    // jobs that may still be using it
	Dirs     []string  `json:"dirs,omitempty"`    // profile directories jobs made, relative to Root
	Expired  []string  `json:"expired,omitempty"` // renamed out of the way, being removed
}

const expiredPrefix = ".daleq-expired-"

// forgetAfter is how long a record outlives its directory, which may be on a disk that is not mounted now.
const forgetAfter = 90 * 24 * time.Hour

func dir(p store.Paths) string { return filepath.Join(p.Root, "build-output") }

func recordPath(p store.Paths, root string) string {
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(dir(p), hex.EncodeToString(sum[:8])+".json")
}

// lock guards the records; it is held for moments only.
func lock(p store.Paths, wait time.Duration) (func(), error) {
	if err := os.MkdirAll(dir(p), 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		release, err := proc.HoldLock(filepath.Join(dir(p), ".lock"))
		if err == nil || !errors.Is(err, proc.ErrLocked) || time.Now().After(deadline) {
			return release, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// update changes the record of root under the lock.
func update(p store.Paths, root string, change func(*record)) error {
	release, err := lock(p, 5*time.Second)
	if err != nil {
		return err
	}
	defer release()
	rec := record{}
	if err := store.ReadJSON(recordPath(p, root), &rec); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	rec.Root = root
	change(&rec)
	return store.WriteJSON(recordPath(p, root), rec)
}

func records(p store.Paths) []record {
	files, _ := filepath.Glob(filepath.Join(dir(p), "*.json"))
	var out []record
	for _, f := range files {
		var rec record
		if store.ReadJSON(f, &rec) == nil && filepath.IsAbs(rec.Root) && recordPath(p, rec.Root) == f {
			out = append(out, rec)
		}
	}
	return out
}

func without(list []string, s string) []string {
	var out []string
	for _, x := range list {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

func with(list []string, s string) []string { return append(without(list, s), s) }

// Tracker watches the build directories of one running job.
type Tracker struct {
	paths store.Paths
	job   string
	roots []*tracked
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
	Logf  func(format string, args ...any)
}

type tracked struct {
	named string // as the job named it
	root  string // symlinks resolved; "" until it exists
	seen  map[string]state
}

// state is a directory as the job found it, or as it was when it was claimed.
type state struct {
	dir     fs.FileInfo
	lock    time.Time // when Cargo made its lock file; zero without one
	claimed bool      // it has daleq's marker
}

func look(full string) (state, bool) {
	fi, err := os.Lstat(full)
	if err != nil {
		return state{}, false
	}
	st := state{dir: fi, claimed: regular(filepath.Join(full, marker))}
	if l, err := os.Lstat(filepath.Join(full, cargoLock)); err == nil {
		st.lock = l.ModTime()
	}
	return st, true
}

// remade reports whether the directory is another one than was seen: the job removed it (cargo clean) and built
// again. Its file number may have been reused, so one daleq already owned also counts as remade when its marker is
// gone and Cargo's lock file is a new one.
func (was state) remade(now state) bool {
	return !os.SameFile(was.dir, now.dir) || (was.claimed && !now.claimed && !now.lock.Equal(was.lock))
}

// claimEvery is how often a running job's directories are looked at. They are claimed while it runs, so a
// supervisor that dies leaves next to nothing unclaimed.
const claimEvery = 2 * time.Second

// Begin notes which directories are already there before a job's command starts. The job must hold its supervisor
// lock. End ends it; both do nothing for a job that names no build directory.
func Begin(p store.Paths, job, cmd, cwd string, env map[string]string, logf func(string, ...any)) *Tracker {
	t := &Tracker{paths: p, job: job, stop: make(chan struct{}), done: make(chan struct{}), Logf: logf}
	work := resolve(filepath.Join(p.Root, "work")) // checkouts there are removed with their job
	for _, named := range Roots(cmd, cwd, env) {
		if real := resolve(named); real == work || strings.HasPrefix(real, work+string(filepath.Separator)) {
			continue
		}
		r := &tracked{named: named, seen: map[string]state{}}
		if real, err := filepath.EvalSymlinks(named); err == nil {
			r.root = real
			if !t.use(r) {
				continue // without its record, a cleanup could not know the job is using it
			}
			for _, d := range subdirs(real) {
				if st, ok := look(filepath.Join(real, d)); ok {
					r.seen[d] = st
				}
			}
		}
		t.roots = append(t.roots, r)
	}
	if len(t.roots) == 0 {
		close(t.done)
		return t
	}
	go func() {
		defer close(t.done)
		tick := time.NewTicker(claimEvery)
		defer tick.Stop()
		for {
			select {
			case <-t.stop:
				t.claim()
				return
			case <-tick.C:
				t.claim()
			}
		}
	}()
	return t
}

// resolve follows the symlinks of the part of path that exists.
func resolve(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(resolve(parent), filepath.Base(path))
}

func (t *Tracker) use(r *tracked) bool {
	err := update(t.paths, r.root, func(rec *record) {
		var running []string // the others; one whose supervisor died never took itself off the list
		for _, id := range rec.Jobs {
			if id != t.job && busy(t.paths, record{Jobs: []string{id}}) {
				running = append(running, id)
			}
		}
		rec.LastUsed, rec.Jobs = time.Now().UTC(), append(running, t.job)
	})
	if err != nil {
		t.Logf("build output in %s is not tracked: %v", r.named, err)
	}
	return err == nil
}

// claim marks the profile directories that appeared since the job started.
func (t *Tracker) claim() {
	for _, r := range t.roots {
		if r.root == "" {
			real, err := filepath.EvalSymlinks(r.named)
			if err != nil {
				continue
			}
			r.root = real
			if !t.use(r) {
				r.root = ""
				continue
			}
		}
		for _, d := range subdirs(r.root) {
			full := filepath.Join(r.root, d)
			now, ok := look(full)
			if was, known := r.seen[d]; !ok || !isProfile(full) || (known && !was.remade(now)) {
				continue
			}
			// The record first: a marker without a record would be a directory nobody removes or reports.
			err := update(t.paths, r.root, func(rec *record) { rec.Dirs = with(rec.Dirs, d) })
			if err == nil {
				err = os.WriteFile(filepath.Join(full, marker), []byte("Made by a daleq job, which removes it when it "+
					"has not been used for a while (build_output_days).\nDelete this file to keep the directory.\n"), 0o600)
			}
			if err != nil {
				t.Logf("build output %s is not tracked: %v", full, err)
				continue
			}
			now.claimed = true
			r.seen[d] = now
		}
	}
}

// End claims what the job made last and notes that it no longer uses its directories.
func (t *Tracker) End() {
	t.once.Do(func() {
		close(t.stop)
		<-t.done
		for _, r := range t.roots {
			if r.root == "" {
				continue
			}
			err := update(t.paths, r.root, func(rec *record) {
				rec.LastUsed, rec.Jobs = time.Now().UTC(), without(rec.Jobs, t.job)
			})
			if err != nil {
				t.Logf("build output in %s: %v", r.named, err)
			}
		}
	})
}

// owned checks, at this moment, that rel under root is a directory a job made.
func owned(root, rel string) bool {
	if !filepath.IsLocal(rel) || rel == "." {
		return false
	}
	if real, err := filepath.EvalSymlinks(root); err != nil || real != root {
		return false
	}
	full := filepath.Join(root, rel)
	if parent := filepath.Dir(full); parent != root && (!realDir(parent) || filepath.Dir(parent) != root) {
		return false
	}
	return isProfile(full) && regular(filepath.Join(full, marker))
}

// Dir is a build directory in a listing.
type Dir struct {
	Path     string
	Bytes    int64
	LastUsed time.Time
	root     string
	rel      string
}

// Limits say when build output goes: unused for MaxAge, or, least recently used first, while all of it takes more
// than MaxBytes. Zero or less means no such limit.
type Limits struct {
	MaxAge   time.Duration
	MaxBytes int64
}

// Clean removes build output of jobs that is over the limits and not in use, and returns what it removed.
func Clean(p store.Paths, lim Limits, logf func(string, ...any)) []Dir {
	if !realDir(dir(p)) {
		return nil
	}
	release, err := proc.HoldLock(filepath.Join(dir(p), ".clean.lock"))
	if err != nil {
		return nil // another process of this home is at it
	}
	defer release()
	for _, rec := range records(p) { // what an interrupted cleanup left
		sweep(p, rec)
	}
	if lim.MaxAge <= 0 && lim.MaxBytes <= 0 {
		return nil
	}
	dirs := tidy(p)
	var total int64
	for _, d := range dirs {
		total += d.Bytes
	}
	var removed []Dir
	for _, d := range dirs {
		old := lim.MaxAge > 0 && time.Since(d.LastUsed) > lim.MaxAge
		over := lim.MaxBytes > 0 && total > lim.MaxBytes
		if !old && !over {
			continue
		}
		ok, err := remove(p, d, lim.MaxAge, old && !over)
		if err != nil {
			logf("build output %s: %v", d.Path, err)
		}
		if !ok {
			continue
		}
		total -= d.Bytes
		removed = append(removed, d)
		logf("removed build output %s: %.1f GB, last used %s", d.Path, float64(d.Bytes)/1e9, d.LastUsed.Local().Format("Jan 2 15:04"))
	}
	return removed
}

// tidy drops what is gone from the records and lists the rest, least recently used first.
func tidy(p store.Paths) []Dir {
	var out []Dir
	for _, rec := range records(p) {
		if _, err := os.Stat(rec.Root); err != nil {
			if time.Since(rec.LastUsed) > forgetAfter {
				if release, err := lock(p, time.Second); err == nil {
					_ = os.Remove(recordPath(p, rec.Root))
					release()
				}
			}
			continue
		}
		gone := map[string]bool{}
		for _, rel := range rec.Dirs {
			if !owned(rec.Root, rel) {
				gone[rel] = true
			}
		}
		if len(gone) > 0 {
			_ = update(p, rec.Root, func(now *record) {
				for rel := range gone {
					if !owned(rec.Root, rel) && !busy(p, *now) { // a job may be between its record and its marker
						now.Dirs = without(now.Dirs, rel)
					}
				}
			})
		}
		out = append(out, rec.list()...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastUsed.Before(out[j].LastUsed) })
	return out
}

// list describes the directories of a record that are still a job's.
func (rec record) list() []Dir {
	var out []Dir
	for _, rel := range rec.Dirs {
		if owned(rec.Root, rel) {
			full := filepath.Join(rec.Root, rel)
			out = append(out, Dir{Path: full, Bytes: Size(full), LastUsed: lastUsed(full, rec.LastUsed), root: rec.Root, rel: rel})
		}
	}
	return out
}

// lastUsed is when a job last used a directory or, if later, when something was last built in it.
func lastUsed(full string, job time.Time) time.Time {
	latest := job
	entries, _ := os.ReadDir(full)
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && e.Name() != marker && fi.ModTime().After(latest) {
			latest = fi.ModTime()
		}
	}
	return latest
}

// busy reports whether a job that uses the build directory is still running.
func busy(p store.Paths, rec record) bool {
	for _, id := range rec.Jobs {
		if lock := p.SupervisorLock(id); regular(lock) && proc.LockHeld(lock) {
			return true
		}
	}
	return false
}

// buildLocks are what Cargo holds while it builds in a profile directory.
var buildLocks = []string{cargoLock, ".cargo-build-lock", ".cargo-artifact-lock"}

// remove removes one directory, unless it is in use. It is renamed first, so a build that starts meanwhile finds
// no half-removed directory. byAge: only its age condemned it, so a use since then spares it.
func remove(p store.Paths, d Dir, maxAge time.Duration, byAge bool) (bool, error) {
	release, err := lock(p, 5*time.Second)
	if err != nil {
		return false, err
	}
	var rec record
	var expired string
	err = func() error {
		defer release()
		if err := store.ReadJSON(recordPath(p, d.root), &rec); err != nil {
			return err
		}
		if busy(p, rec) || !owned(d.root, d.rel) || (byAge && time.Since(lastUsed(d.Path, rec.LastUsed)) <= maxAge) {
			return nil
		}
		var held []func()
		letGo := func() {
			for _, r := range held {
				r()
			}
			held = nil
		}
		defer func() { letGo() }()
		for _, name := range buildLocks {
			if f := filepath.Join(d.Path, name); regular(f) {
				r, err := proc.HoldLock(f)
				if errors.Is(err, proc.ErrLocked) {
					return nil // someone is building there
				}
				if err != nil {
					return err
				}
				held = append(held, r)
			}
		}
		b := make([]byte, 6)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		name := expiredPrefix + hex.EncodeToString(b)
		rec.Expired = append(rec.Expired, name)
		if err := store.WriteJSON(recordPath(p, d.root), rec); err != nil {
			return err
		}
		if renameNeedsClosed {
			letGo()
		}
		if err := os.Rename(d.Path, filepath.Join(d.root, name)); err != nil {
			rec.Expired = without(rec.Expired, name)
			_ = store.WriteJSON(recordPath(p, d.root), rec)
			return err
		}
		expired = name
		rec.Dirs = without(rec.Dirs, d.rel)
		return store.WriteJSON(recordPath(p, d.root), rec)
	}()
	if expired == "" {
		return false, err
	}
	sweep(p, rec)
	return true, err
}

// sweep removes the directories a cleanup renamed.
func sweep(p store.Paths, rec record) {
	if real, err := filepath.EvalSymlinks(rec.Root); err != nil || real != rec.Root {
		return
	}
	for _, name := range rec.Expired {
		if !strings.HasPrefix(name, expiredPrefix) || filepath.Base(name) != name {
			continue
		}
		if os.RemoveAll(filepath.Join(rec.Root, name)) == nil {
			_ = update(p, rec.Root, func(now *record) { now.Expired = without(now.Expired, name) })
		}
	}
}

// Survey lists the build output daleq will remove once it is old, and the profile directories in the build
// directories of its jobs that it cannot prove a job made and so never removes. It changes nothing.
func Survey(p store.Paths) (tracked, unproven []Dir) {
	roots := map[string]bool{}
	for _, rec := range records(p) {
		roots[rec.Root] = true
		tracked = append(tracked, rec.list()...)
	}
	mine := map[string]bool{}
	for _, d := range tracked {
		mine[d.Path] = true
	}
	specs, _ := filepath.Glob(filepath.Join(p.Jobs(), "*", "spec.json"))
	env := EnvMap(os.Environ())
	for _, f := range specs { // jobs from before daleq kept records
		var spec struct {
			Cmd, Cwd string
			Env      map[string]string
		}
		data, err := os.ReadFile(f)
		if err != nil || json.Unmarshal(data, &spec) != nil {
			continue
		}
		merged := map[string]string{"HOME": env["HOME"], "USERPROFILE": env["USERPROFILE"]}
		for k, v := range spec.Env {
			merged[k] = v
		}
		for _, r := range Roots(spec.Cmd, spec.Cwd, merged) {
			if real, err := filepath.EvalSymlinks(r); err == nil {
				roots[real] = true
			}
		}
	}
	for root := range roots {
		for _, rel := range subdirs(root) {
			if full := filepath.Join(root, rel); isProfile(full) && !mine[full] {
				unproven = append(unproven, Dir{Path: full, Bytes: Size(full), LastUsed: lastUsed(full, time.Time{})})
			}
		}
	}
	sort.Slice(unproven, func(i, j int) bool { return unproven[i].Bytes > unproven[j].Bytes })
	return tracked, unproven
}

// Size is what the files under a directory take; a file with several names (Cargo links its artifacts) counts once.
func Size(root string) int64 {
	var n int64
	seen := map[string]bool{}
	_ = filepath.WalkDir(root, func(_ string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return nil
		}
		fi, err := e.Info()
		if err != nil {
			return nil
		}
		if id, linked := linkID(fi); linked {
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		n += fi.Size()
		return nil
	})
	return n
}

// LowDisk says how little room is left on the disk of path, when that is less than a tenth of it and less than
// 50 GB; "" when there is enough, or it cannot be told.
func LowDisk(path string) string {
	free, total, err := diskSpace(path)
	if err != nil {
		return ""
	}
	return lowDisk(free, total)
}

func lowDisk(free, total uint64) string {
	if total == 0 || free >= 50e9 || free >= total/10 {
		return ""
	}
	return fmt.Sprintf("%.1f GB of %.0f GB free", float64(free)/1e9, float64(total)/1e9)
}
