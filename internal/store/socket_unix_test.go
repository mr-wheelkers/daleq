//go:build !windows

package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShortHomeKeepsSocketInHome(t *testing.T) {
	t.Setenv("TASKD_SOCKET", "")
	p := Paths{Root: "/tmp/h"}
	if p.Socket() != "/tmp/h/taskd.sock" || p.SocketIsFallback() {
		t.Fatal(p.Socket())
	}
	if err := p.PrepareSocket(); err != nil {
		t.Fatal(err)
	}
}

func TestLongHomeFallsBackToShortSocket(t *testing.T) {
	t.Setenv("TASKD_SOCKET", "")
	long := "/tmp/" + strings.Repeat("deep/", 30)
	a, b := Paths{Root: long + "a"}, Paths{Root: long + "b"}
	if len(a.Socket()) > MaxSocketPath || filepath.Dir(a.Socket()) != ShortSocketDir() || !a.SocketIsFallback() {
		t.Fatal(a.Socket())
	}
	if a.Socket() == b.Socket() || a.Socket() != (Paths{Root: long + "a"}).Socket() {
		t.Fatal("fallback must be stable per home and differ between homes")
	}
	if err := a.PrepareSocket(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(ShortSocketDir()); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("%v %v", fi.Mode(), err)
	}
}

func TestExplicitSocketWins(t *testing.T) {
	t.Setenv("TASKD_SOCKET", "/tmp/x.sock")
	p := Paths{Root: "/tmp/" + strings.Repeat("deep/", 30)}
	if p.Socket() != "/tmp/x.sock" || p.SocketIsFallback() {
		t.Fatal(p.Socket())
	}
}

func TestPrivateDirCheck(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o777)
	if err := checkPrivateDir(dir); err == nil {
		t.Fatal("a world-writable directory passed")
	}
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(dir, link)
	os.Chmod(dir, 0o700)
	if err := checkPrivateDir(link); err == nil {
		t.Fatal("a symlink passed")
	}
}
