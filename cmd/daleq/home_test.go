package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// fakeUser gives the test a home directory of its own, so the per-OS state directory is a fresh one.
func fakeUser(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the per-OS state directory follows USERPROFILE and the legacy home there")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("DALEQ_HOME", "")
	return home
}

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func move(t *testing.T, to string) (int, string, error) {
	t.Helper()
	root, source := store.RootSource()
	var out bytes.Buffer
	code, err := homeCmd(store.Paths{Root: root}, source, []string{to}, &out)
	return code, out.String(), err
}

func TestHomeMovesAndComesBack(t *testing.T) {
	user := fakeUser(t)
	base := store.BaseRoot()
	put(t, filepath.Join(base, "config.json"), `{"retain_days": 3}`)
	put(t, filepath.Join(base, "cluster", "node.key"), "key")
	put(t, filepath.Join(base, "jobs", "j1", "job.json"), "{}")
	put(t, filepath.Join(base, "blobs", "ab", "cache"), "cache")
	put(t, filepath.Join(base, "daemon.log"), "log")
	to := filepath.Join(user, "disk", "daleq")
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out, err := move(t, to); code != 0 || err != nil {
		t.Fatalf("%d %v %s", code, err, out)
	}
	if root, source := store.RootSource(); root != to || source != store.FromChoice {
		t.Fatalf("home is %s (%s)", root, source)
	}
	for _, f := range []string{"config.json", "cluster/node.key", "jobs/j1/job.json"} {
		if _, err := os.Stat(filepath.Join(to, f)); err != nil {
			t.Errorf("%s did not move: %v", f, err)
		}
	}
	for _, f := range []string{"blobs", "daemon.log", "config.json"} {
		if _, err := os.Stat(filepath.Join(base, f)); err == nil {
			t.Errorf("%s is still in the old place", f)
		}
	}
	if _, err := os.Stat(filepath.Join(to, ".daleq-moving")); err == nil {
		t.Error("the move left its marker")
	}
	// And back to the default place.
	if code, out, err := move(t, base); code != 0 || err != nil {
		t.Fatalf("%d %v %s", code, err, out)
	}
	if root, source := store.RootSource(); root != base || source != store.FromDefault {
		t.Fatalf("home is %s (%s)", root, source)
	}
	if _, err := os.Stat(filepath.Join(base, "cluster", "node.key")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(to); err == nil {
		t.Error("the folder chosen before is still there")
	}
}

func TestHomeRefusesAFolderWithFilesInIt(t *testing.T) {
	user := fakeUser(t)
	to := filepath.Join(user, "Documents")
	put(t, filepath.Join(to, "thesis.txt"), "mine")
	if code, _, err := move(t, to); code == 0 || err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("%d %v", code, err)
	}
	if root, _ := store.RootSource(); root != store.BaseRoot() {
		t.Fatal(root)
	}
}

func TestHomeRefusesWhileJobsRun(t *testing.T) {
	user := fakeUser(t)
	p := store.Paths{Root: store.BaseRoot()}
	put(t, p.SupervisorLock("j"), "")
	release, err := proc.HoldLock(p.SupervisorLock("j"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if code, _, err := move(t, filepath.Join(user, "elsewhere")); code == 0 || err == nil || !strings.Contains(err.Error(), "running") {
		t.Fatalf("%d %v", code, err)
	}
}

func TestHomeRefusesWhenDALEQ_HOMEDecides(t *testing.T) {
	user := fakeUser(t)
	t.Setenv("DALEQ_HOME", filepath.Join(user, "pinned"))
	if code, _, err := move(t, filepath.Join(user, "elsewhere")); code == 0 || err == nil {
		t.Fatalf("%d %v", code, err)
	}
}

// A chosen folder on a disk that is not connected: daleq stops, and does not start an empty home in its place.
func TestMissingFolderStopsDaleq(t *testing.T) {
	user := fakeUser(t)
	gone := filepath.Join(user, "Volumes", "External", "daleq")
	put(t, store.PointerFile(store.BaseRoot()), gone+"\n")
	var out, errb bytes.Buffer
	if code := run([]string{"list"}, &out, &errb); code != 4 || !strings.Contains(errb.String(), "is its disk connected") {
		t.Fatalf("%d: %s", code, errb.String())
	}
	if _, err := os.Stat(gone); err == nil {
		t.Fatal("made the missing folder")
	}
	out.Reset()
	if code := run([]string{"home"}, &out, &errb); code != 0 || !strings.Contains(out.String(), gone) {
		t.Fatalf("%d: %s", code, out.String())
	}
}

func TestHomeDisksListsTheUsersDisk(t *testing.T) {
	var out bytes.Buffer
	if code, err := homeCmd(store.Paths{Root: t.TempDir()}, store.FromDefault, []string{"--disks"}, &out); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if !strings.Contains(out.String(), "free of") {
		t.Fatalf("%q", out.String())
	}
}
