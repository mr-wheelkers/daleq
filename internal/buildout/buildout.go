package buildout

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/disks"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Dir is where the build folders are: <home>/builds/<project>, one per source repository, kept between its jobs so
// that their builds are warm.
func Dir(p store.Paths) string { return filepath.Join(p.Root, "builds") }

// ForProject is the build folder of a project, by the key its repository cache has.
func ForProject(p store.Paths, key string) string { return filepath.Join(Dir(p), key) }

// Env is what a job running in a checkout gets: its build folder as DALEQ_BUILD, and Cargo builds into it. A job
// that sets CARGO_TARGET_DIR itself keeps its own (Outside checks where).
func Env(build string, env map[string]string) map[string]string {
	out := map[string]string{"DALEQ_BUILD": build}
	if _, set := env["CARGO_TARGET_DIR"]; !set {
		out["CARGO_TARGET_DIR"] = filepath.Join(build, "cargo")
	}
	for k, v := range env {
		out[k] = v
	}
	return out
}

// Outside returns the first build directory a job names, in its command or its environment, that is outside both
// daleq's folder and the job's own checkout; "" when there is none. A job from another machine must not build
// there: nothing would ever remove it.
func Outside(p store.Paths, cmd, cwd string, env map[string]string) string {
	for _, r := range Roots(cmd, cwd, env) {
		if !inside(resolve(r), resolve(p.Root)) {
			return r
		}
	}
	return ""
}

func inside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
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

// lastUsedFile is touched whenever a job starts and ends in a build folder.
const lastUsedFile = ".last-used"

// users holds one file per job using the build folder, named by its id.
const users = ".users"

// Use notes that a job starts using a build folder, which it makes if needed.
func Use(p store.Paths, build, job string) error {
	if err := os.MkdirAll(filepath.Join(build, users), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(build, users, job), nil, 0o600); err != nil {
		return err
	}
	return touch(build)
}

// Done notes that a job no longer uses its build folder.
func Done(build, job string) {
	_ = os.Remove(filepath.Join(build, users, job))
	_ = touch(build)
}

func touch(build string) error {
	f := filepath.Join(build, lastUsedFile)
	now := time.Now()
	if err := os.Chtimes(f, now, now); err == nil {
		return nil
	}
	return os.WriteFile(f, nil, 0o600)
}

// startGrace is how long a job counts as using a folder before its supervisor runs, and after a node died
// without saying it was done.
const startGrace = time.Hour

// busy reports whether a job or a build is using the folder.
func busy(p store.Paths, build string) bool {
	entries, _ := os.ReadDir(filepath.Join(build, users))
	for _, e := range entries {
		lock := p.SupervisorLock(e.Name())
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) < startGrace {
			return true
		}
		if _, err := os.Stat(lock); err == nil && proc.LockHeld(lock) {
			return true
		}
	}
	held := false
	_ = filepath.WalkDir(build, func(path string, e fs.DirEntry, err error) error {
		if err != nil || held {
			return filepath.SkipDir
		}
		if rel, _ := filepath.Rel(build, path); strings.Count(rel, string(filepath.Separator)) > 3 {
			return filepath.SkipDir // Cargo's locks are in <target>/<profile> and <target>/<triple>/<profile>
		}
		if !e.IsDir() && isBuildLock(e.Name()) && proc.LockHeld(path) {
			held = true
		}
		return nil
	})
	return held
}

func isBuildLock(name string) bool {
	return name == ".cargo-lock" || name == ".cargo-build-lock" || name == ".cargo-artifact-lock"
}

// Folder is a build folder in a listing.
type Folder struct {
	Path     string
	Bytes    int64
	LastUsed time.Time
}

// List lists the build folders, least recently used first.
func List(p store.Paths) []Folder {
	entries, _ := os.ReadDir(Dir(p))
	var out []Folder
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		path := filepath.Join(Dir(p), e.Name())
		used := time.Time{}
		if fi, err := os.Stat(filepath.Join(path, lastUsedFile)); err == nil {
			used = fi.ModTime()
		} else if fi, err := e.Info(); err == nil {
			used = fi.ModTime()
		}
		out = append(out, Folder{Path: path, Bytes: Size(path), LastUsed: used})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastUsed.Before(out[j].LastUsed) })
	return out
}

// Limits say when a build folder goes: unused for MaxAge, or, least recently used first, while all of them take
// more than MaxBytes. Zero or less means no such limit.
type Limits struct {
	MaxAge   time.Duration
	MaxBytes int64
}

const expiredPrefix = ".expired-"

// Clean removes the build folders over the limits that no job or build is using, and returns them.
func Clean(p store.Paths, lim Limits, logf func(string, ...any)) []Folder {
	if _, err := os.Stat(Dir(p)); err != nil {
		return nil
	}
	release, err := proc.HoldLock(filepath.Join(Dir(p), ".clean.lock"))
	if err != nil {
		return nil // another process of this home is at it
	}
	defer release()
	sweep(p) // what an interrupted cleanup left
	if lim.MaxAge <= 0 && lim.MaxBytes <= 0 {
		return nil
	}
	folders := List(p)
	var total int64
	for _, f := range folders {
		total += f.Bytes
	}
	var removed []Folder
	for _, f := range folders {
		old := lim.MaxAge > 0 && time.Since(f.LastUsed) > lim.MaxAge
		if !old && !(lim.MaxBytes > 0 && total > lim.MaxBytes) {
			continue
		}
		if busy(p, f.Path) {
			continue
		}
		if err := remove(p, f.Path); err != nil {
			logf("build folder %s: %v", f.Path, err)
			continue
		}
		total -= f.Bytes
		removed = append(removed, f)
		logf("removed build folder %s: %s, last used %s", f.Path, disks.GB(uint64(f.Bytes)), f.LastUsed.Local().Format("Jan 2 15:04"))
	}
	return removed
}

// remove renames a folder out of the way first, so that a job starting meanwhile finds none rather than half of
// one, then deletes it.
func remove(p store.Paths, path string) error {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	gone := filepath.Join(Dir(p), expiredPrefix+hex.EncodeToString(b))
	if err := os.Rename(path, gone); err != nil {
		return err
	}
	return os.RemoveAll(gone)
}

func sweep(p store.Paths) {
	left, _ := filepath.Glob(filepath.Join(Dir(p), expiredPrefix+"*"))
	for _, d := range left {
		_ = os.RemoveAll(d)
	}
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

// Refusal explains why a job from another machine may not run here.
func Refusal(p store.Paths, dir string) error {
	return fmt.Errorf("this machine builds jobs from other machines only inside daleq's folder (%s), "+
		"which it cleans up; %s is outside it. Leave CARGO_TARGET_DIR unset (daleq points it at the job's build "+
		"folder), or build under $DALEQ_BUILD", p.Root, dir)
}
