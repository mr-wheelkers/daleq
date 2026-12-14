package buildout

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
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

func home(t *testing.T) store.Paths {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := store.Paths{Root: root}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnvPointsCargoAtTheBuildFolder(t *testing.T) {
	got := Env("/h/builds/p", map[string]string{"X": "1"})
	if got["CARGO_TARGET_DIR"] != filepath.Join("/h/builds/p", "cargo") || got["DALEQ_BUILD"] != "/h/builds/p" || got["X"] != "1" {
		t.Errorf("%v", got)
	}
	if got := Env("/b", map[string]string{"CARGO_TARGET_DIR": "/mine"}); got["CARGO_TARGET_DIR"] != "/mine" {
		t.Errorf("overrode the job's own: %v", got)
	}
}

func TestOutside(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh")
	}
	p := home(t)
	cwd := filepath.Join(p.Root, "work", "j", "app")
	env := map[string]string{"HOME": "/users/me", "DALEQ_BUILD": filepath.Join(p.Root, "builds", "k")}
	for cmd, bad := range map[string]bool{
		"cargo test": false,
		"CARGO_TARGET_DIR=$DALEQ_BUILD/fast cargo test":            false,
		"CARGO_TARGET_DIR=target-2 cargo test":                     false, // in the checkout, which is in daleq's folder
		"export CARGO_TARGET_DIR=$HOME/forge-target/a; cargo test": true,
		"cargo build --target-dir /tmp/t":                          true,
	} {
		if got := Outside(p, cmd, cwd, env); (got != "") != bad {
			t.Errorf("%s: %q", cmd, got)
		}
	}
	env["CARGO_TARGET_DIR"] = "/elsewhere"
	if Outside(p, "cargo test", cwd, env) == "" {
		t.Error("the environment points outside")
	}
	if msg := Refusal(p, "/elsewhere").Error(); !strings.Contains(msg, p.Root) || !strings.Contains(msg, "DALEQ_BUILD") {
		t.Error(msg)
	}
}

// project makes a build folder a job used, last at the given age, with size bytes of Cargo output.
func project(t *testing.T, p store.Paths, key string, size int, age time.Duration) string {
	t.Helper()
	build := ForProject(p, key)
	if err := Use(p, build, "job-"+key); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(build, "cargo", "debug")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, n := range map[string]int{".cargo-lock": 0, "app": size} {
		if err := os.WriteFile(filepath.Join(profile, name), make([]byte, n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	Done(build, "job-"+key)
	at := time.Now().Add(-age)
	if err := os.Chtimes(filepath.Join(build, lastUsedFile), at, at); err != nil {
		t.Fatal(err)
	}
	return build
}

func there(path string) bool { _, err := os.Stat(path); return err == nil }

func TestCleanRemovesOldFolders(t *testing.T) {
	p := home(t)
	old, fresh := project(t, p, "old", 10, 8*24*time.Hour), project(t, p, "fresh", 10, time.Hour)
	if got := Clean(p, Limits{MaxAge: 7 * 24 * time.Hour}, t.Logf); len(got) != 1 || got[0].Path != old {
		t.Fatalf("%v", got)
	}
	if there(old) || !there(fresh) {
		t.Errorf("old there %v, fresh there %v", there(old), there(fresh))
	}
	if left, _ := filepath.Glob(filepath.Join(Dir(p), expiredPrefix+"*")); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

func TestCleanKeepsToTheBudgetLeastRecentlyUsedFirst(t *testing.T) {
	p := home(t)
	a, b, c := project(t, p, "a", 1000, 3*time.Hour), project(t, p, "b", 1000, 2*time.Hour), project(t, p, "c", 1000, time.Hour)
	if got := Clean(p, Limits{MaxBytes: 5000}, t.Logf); len(got) != 0 {
		t.Fatalf("removed %v under the budget", got)
	}
	Clean(p, Limits{MaxBytes: 2500}, t.Logf)
	if there(a) || !there(b) || !there(c) {
		t.Errorf("a %v b %v c %v", there(a), there(b), there(c))
	}
}

func TestCleanLeavesFoldersInUse(t *testing.T) {
	p := home(t)
	all := Limits{MaxAge: time.Nanosecond, MaxBytes: 1}
	build := project(t, p, "k", 10, 30*24*time.Hour)

	// A job that is starting: its supervisor is not running yet.
	if err := Use(p, build, "starting"); err != nil {
		t.Fatal(err)
	}
	Clean(p, all, t.Logf)
	if !there(build) {
		t.Fatal("removed the folder of a job that is starting")
	}
	Done(build, "starting")

	// A running job holds its supervisor lock (and after an hour still counts).
	if err := Use(p, build, "running"); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * startGrace)
	_ = os.Chtimes(filepath.Join(build, users, "running"), old, old)
	_ = os.MkdirAll(p.JobDir("running"), 0o700)
	release, err := proc.HoldLock(p.SupervisorLock("running"))
	if err != nil {
		t.Fatal(err)
	}
	Clean(p, all, t.Logf)
	if !there(build) {
		t.Fatal("removed the folder of a running job")
	}
	release()

	// The node died without saying the job was done: after an hour the note no longer counts.
	Clean(p, all, t.Logf)
	if there(build) {
		t.Fatal("a stale note kept the folder")
	}
}

func TestCleanLeavesAFolderCargoIsBuildingIn(t *testing.T) {
	p := home(t)
	build := project(t, p, "k", 10, 30*24*time.Hour)
	release, err := proc.HoldLock(filepath.Join(build, "cargo", "debug", ".cargo-lock"))
	if err != nil {
		t.Fatal(err)
	}
	Clean(p, Limits{MaxAge: time.Nanosecond}, t.Logf)
	if !there(build) {
		t.Fatal("removed it under a running build")
	}
	release()
	Clean(p, Limits{MaxAge: time.Nanosecond}, t.Logf)
	if there(build) {
		t.Fatal("not removed once the build ended")
	}
}

func TestCleanFinishesAnInterruptedCleanup(t *testing.T) {
	p := home(t)
	left := filepath.Join(Dir(p), expiredPrefix+"abc", "cargo")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatal(err)
	}
	Clean(p, Limits{MaxAge: 7 * 24 * time.Hour}, t.Logf)
	if there(filepath.Dir(left)) {
		t.Fatal("left a half-removed folder")
	}
}

func TestCleanNeverLeavesTheBuildsFolder(t *testing.T) {
	p := home(t)
	outside := filepath.Join(p.Root, "jobs", "keep")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	build := project(t, p, "k", 10, 30*24*time.Hour)
	if err := os.Symlink(outside, filepath.Join(Dir(p), "linked")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(outside, filepath.Join(build, "cargo", "link")); err != nil {
		t.Skip(err)
	}
	Clean(p, Limits{MaxAge: time.Nanosecond}, t.Logf)
	if !there(outside) || there(build) {
		t.Fatalf("outside there %v, build there %v", there(outside), there(build))
	}
}
