package buildout

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

func TestRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix paths")
	}
	env := map[string]string{"HOME": "/h", "D": "/d d"}
	for cmd, want := range map[string][]string{
		`export PATH=$HOME/bin:$PATH CARGO_TARGET_DIR=$HOME/forge/a; cargo test`: {"/h/forge/a"},
		`CARGO_TARGET_DIR="$HOME/a b/c" cargo build`:                             {"/h/a b/c"},
		`CARGO_TARGET_DIR="${D}"/x cargo build`:                                  {"/d d/x"},
		`CARGO_TARGET_DIR=~/t cargo build`:                                       {"/h/t"},
		`CARGO_TARGET_DIR=/a\ b cargo build`:                                     {"/a b"},
		`cargo build --target-dir /x && cargo test --target-dir=/y`:              {"/x", "/y"},
		`CARGO_TARGET_DIR=/x cargo build; CARGO_TARGET_DIR=/x cargo test`:        {"/x"},
		`CARGO_TARGET_DIR=out cargo build`:                                       {"/w/out"},
		`bash -c 'CARGO_TARGET_DIR=/q cargo build'`:                              {"/q"},
		// Only a shell could tell these.
		`CARGO_TARGET_DIR=$(mktemp -d) cargo build`: nil,
		"CARGO_TARGET_DIR=`mktemp -d` cargo build":  nil,
		`T=/x; CARGO_TARGET_DIR=$T/a cargo build`:   nil,
		`CARGO_TARGET_DIR='$HOME'/a cargo build`:    {"/w/$HOME/a"},
		`CARGO_TARGET_DIR=/ cargo build`:            nil,
		`CARGO_TARGET_DIR= cargo build`:             nil,
		`cargo build; echo $CARGO_TARGET_DIR=x`:     nil,
		`MY_CARGO_TARGET_DIR=/no cargo build`:       nil,
	} {
		if got := Roots(cmd, "/w", env); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q, want %q", cmd, got, want)
		}
	}
	if got := Roots("cargo build", "/w", map[string]string{"CARGO_TARGET_DIR": "/e"}); !reflect.DeepEqual(got, []string{"/e"}) {
		t.Errorf("from the environment: %q", got)
	}
}

type fixture struct {
	t    *testing.T
	p    store.Paths
	root string // a build directory that exists
}

func setup(t *testing.T) fixture {
	t.Helper()
	p := store.Paths{Root: t.TempDir()}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return fixture{t, p, root}
}

func (f fixture) write(rel string, size int) {
	f.t.Helper()
	path := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// profile builds into rel as Cargo does.
func (f fixture) profile(rel string, size int) {
	f.write(filepath.Join(rel, cargoLock), 0)
	f.write(filepath.Join(rel, "app"), size)
}

func (f fixture) begin(job string) *Tracker {
	return Begin(f.p, job, "cargo build", f.t.TempDir(), map[string]string{"CARGO_TARGET_DIR": f.root}, f.t.Logf)
}

func (f fixture) job(id string, work func()) {
	tr := f.begin(id)
	work()
	tr.End()
}

// age makes everything look last used that long ago.
func (f fixture) age(d time.Duration) {
	f.t.Helper()
	at := time.Now().Add(-d)
	for _, rec := range records(f.p) {
		if rec.Root != f.root {
			continue
		}
		if err := update(f.p, rec.Root, func(r *record) { r.LastUsed = at }); err != nil {
			f.t.Fatal(err)
		}
	}
	_ = filepath.Walk(f.root, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			_ = os.Chtimes(p, at, at)
		}
		return nil
	})
}

func (f fixture) clean(lim Limits) int { return len(Clean(f.p, lim, f.t.Logf)) }

func (f fixture) want(there bool, rels ...string) {
	f.t.Helper()
	for _, rel := range rels {
		if _, err := os.Lstat(filepath.Join(f.root, rel)); (err == nil) != there {
			f.t.Errorf("%s there: %v, want %v", rel, err == nil, there)
		}
	}
}

const week = 7 * 24 * time.Hour

var weekly = Limits{MaxAge: week}

func TestRemovesWhatAJobMadeOnceItIsOld(t *testing.T) {
	f := setup(t)
	f.job("j", func() {
		f.profile("release", 10)
		f.profile("wasm32-unknown-unknown/debug", 10)
		f.write("det/hash.txt", 5) // results: not Cargo's
		f.write("determinism.txt", 5)
	})
	if f.clean(weekly) != 0 {
		t.Fatal("removed fresh build output")
	}
	f.age(8 * 24 * time.Hour)
	if n := f.clean(weekly); n != 2 {
		t.Errorf("removed %d directories, want 2", n)
	}
	f.want(false, "release", "wasm32-unknown-unknown/debug")
	f.want(true, "det/hash.txt", "determinism.txt")
	if left, _ := filepath.Glob(filepath.Join(f.root, expiredPrefix+"*")); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

func TestNeverRemovesWhatWasThereBefore(t *testing.T) {
	f := setup(t)
	f.profile("release", 10)      // the user's own build
	f.write("debug/notes.txt", 5) // the user's folder, which the job then builds in
	f.job("j", func() { f.profile("release", 20); f.profile("debug", 10) })
	f.age(30 * 24 * time.Hour)
	f.clean(Limits{MaxAge: week, MaxBytes: 1})
	f.want(true, "release/app", "debug/app", "debug/notes.txt")
	tracked, unproven := Survey(f.p)
	if len(tracked) != 0 || len(unproven) != 2 {
		t.Errorf("tracked %v, unproven %v", tracked, unproven)
	}
}

func TestALaterJobResetsTheClock(t *testing.T) {
	f := setup(t)
	f.job("one", func() { f.profile("debug", 10) })
	f.age(8 * 24 * time.Hour)
	f.job("two", func() {})
	f.clean(weekly)
	f.want(true, "debug/app")
}

func TestABuildByHandResetsTheClock(t *testing.T) {
	f := setup(t)
	f.job("one", func() { f.profile("debug", 10) })
	f.age(8 * 24 * time.Hour)
	f.write("debug/app", 11)
	f.clean(weekly)
	f.want(true, "debug/app")
}

func TestCleanedAndBuiltAgainByAJob(t *testing.T) {
	f := setup(t)
	f.job("one", func() { f.profile("debug", 10) })
	f.age(time.Hour)
	f.job("two", func() {
		_ = os.RemoveAll(filepath.Join(f.root, "debug"))
		f.profile("debug", 10)
	})
	f.age(8 * 24 * time.Hour)
	f.clean(weekly)
	f.want(false, "debug")
}

func TestRemadeByTheUserIsTheUsers(t *testing.T) {
	f := setup(t)
	f.job("one", func() { f.profile("debug", 10) })
	_ = os.RemoveAll(filepath.Join(f.root, "debug"))
	f.profile("debug", 10)
	f.job("two", func() {})
	f.age(30 * 24 * time.Hour)
	f.clean(weekly)
	f.want(true, "debug/app")
}

func TestKeepsADirectoryWhoseMarkerTheUserDeleted(t *testing.T) {
	f := setup(t)
	f.job("one", func() { f.profile("debug", 10) })
	_ = os.Remove(filepath.Join(f.root, "debug", marker))
	f.job("two", func() { f.write("debug/app", 12) })
	f.age(30 * 24 * time.Hour)
	f.clean(Limits{MaxAge: week, MaxBytes: 1})
	f.want(true, "debug/app")
}

func TestOverBudgetTheLeastRecentlyUsedGoesFirst(t *testing.T) {
	f := setup(t)
	g := f
	g.root, _ = filepath.EvalSymlinks(t.TempDir())
	f.job("old", func() { f.profile("debug", 1000) })
	g.job("new", func() { g.profile("debug", 1000) })
	f.age(2 * time.Hour)
	g.age(time.Hour)
	if f.clean(Limits{MaxBytes: 10_000}) != 0 {
		t.Error("removed output under the budget")
	}
	f.clean(Limits{MaxBytes: 1900})
	f.want(false, "debug")
	g.want(true, "debug/app")
}

func TestLeavesWhatIsInUse(t *testing.T) {
	f := setup(t)
	all := Limits{MaxAge: time.Nanosecond, MaxBytes: 1}
	// A running job holds its supervisor lock.
	if err := os.MkdirAll(f.p.JobDir("j"), 0o700); err != nil {
		t.Fatal(err)
	}
	release, err := proc.HoldLock(f.p.SupervisorLock("j"))
	if err != nil {
		t.Fatal(err)
	}
	tr := f.begin("j")
	f.profile("debug", 10)
	tr.waitClaimed(t)
	f.clean(all)
	f.want(true, "debug/app")
	tr.End()
	release()
	// So does a build by hand, with Cargo's own lock.
	release, err = proc.HoldLock(filepath.Join(f.root, "debug", cargoLock))
	if err != nil {
		t.Fatal(err)
	}
	f.clean(all)
	f.want(true, "debug/app")
	release()
	f.clean(all)
	f.want(false, "debug")
}

// waitClaimed waits until the running tracker claimed the job's directory: it does so while the job runs.
func (t *Tracker) waitClaimed(tt *testing.T) {
	tt.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if recs := records(t.paths); len(recs) == 1 && len(recs[0].list()) == 1 {
			return
		}
	}
	tt.Fatal("not claimed while the job runs")
}

func TestFollowsNoSymlinkInsideTheBuildDirectory(t *testing.T) {
	f := setup(t)
	outside := fixture{t, f.p, t.TempDir()}
	outside.profile("precious", 10)
	f.job("j", func() {
		if err := os.Symlink(filepath.Join(outside.root, "precious"), filepath.Join(f.root, "release")); err != nil {
			t.Skip(err)
		}
		f.profile("debug", 10)
	})
	// The owned directory is later swapped for a link.
	_ = os.Rename(filepath.Join(f.root, "debug"), filepath.Join(outside.root, "moved"))
	if err := os.Symlink(filepath.Join(outside.root, "moved"), filepath.Join(f.root, "debug")); err != nil {
		t.Fatal(err)
	}
	f.age(30 * 24 * time.Hour)
	f.clean(Limits{MaxAge: week, MaxBytes: 1})
	outside.want(true, "precious/app", "moved/app")
}

func TestABuildDirectoryReachedThroughASymlink(t *testing.T) {
	f := setup(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.root, link); err != nil {
		t.Skip(err)
	}
	tr := Begin(f.p, "j", "cargo build", t.TempDir(), map[string]string{"CARGO_TARGET_DIR": filepath.Join(link, "new")}, t.Logf)
	f.profile("new/debug", 10)
	tr.End()
	f.root = filepath.Join(f.root, "new")
	f.age(8 * 24 * time.Hour)
	f.clean(weekly)
	f.want(false, "debug")
	f.want(true, ".")
}

// A record is a file: one that points elsewhere must not get anything else removed.
func TestARecordCannotPointOutside(t *testing.T) {
	f := setup(t)
	f.profile("a/debug", 10)
	f.write("a/debug/"+marker, 1)
	root := filepath.Join(f.root, "b")
	_ = os.Mkdir(root, 0o755)
	if err := update(f.p, root, func(r *record) {
		r.Dirs, r.Expired = []string{"../a/debug", "."}, []string{"../a", expiredPrefix + "/../../a"}
	}); err != nil {
		t.Fatal(err)
	}
	f.clean(Limits{MaxAge: time.Nanosecond, MaxBytes: 1})
	f.want(true, "a/debug/app", "b")
}

func TestFinishesAnInterruptedCleanup(t *testing.T) {
	f := setup(t)
	f.write(expiredPrefix+"abc/app", 10)
	if err := update(f.p, f.root, func(r *record) { r.Expired = []string{expiredPrefix + "abc"} }); err != nil {
		t.Fatal(err)
	}
	f.clean(weekly)
	f.want(false, expiredPrefix+"abc")
}

func TestSurveyFindsWhatOlderJobsLeft(t *testing.T) {
	f := setup(t)
	f.profile("release", 10)
	spec := map[string]any{"cmd": "cargo build", "cwd": t.TempDir(), "env": map[string]string{"CARGO_TARGET_DIR": f.root}}
	if err := store.WriteJSON(f.p.Spec("old"), spec); err != nil {
		t.Fatal(err)
	}
	if _, unproven := Survey(f.p); len(unproven) != 1 || unproven[0].Path != filepath.Join(f.root, "release") {
		t.Errorf("%v", unproven)
	}
}

func TestCheckoutsAreNotTracked(t *testing.T) {
	f := setup(t)
	Begin(f.p, "j", "CARGO_TARGET_DIR=out cargo build", filepath.Join(f.p.Root, "work", "j"), nil, t.Logf).End()
	if recs := records(f.p); len(recs) != 0 {
		t.Errorf("%+v", recs)
	}
}

func TestLowDisk(t *testing.T) {
	for _, c := range []struct {
		free, total uint64
		low         bool
	}{{10e9, 490e9, true}, {60e9, 2000e9, false}, {52e9, 490e9, false}, {5e9, 30e9, false}, {2e9, 30e9, true}, {0, 0, false}} {
		if got := lowDisk(c.free, c.total) != ""; got != c.low {
			t.Errorf("%v of %v: %v", c.free, c.total, got)
		}
	}
	if _, total, err := diskSpace(t.TempDir()); err != nil || total == 0 {
		t.Errorf("disk space: %v, %v", total, err)
	}
}
