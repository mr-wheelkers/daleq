package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A daemon that waited as a standby must notice that an update put another binary where its own was: it holds
// the old version in memory, and taking over with it would undo the update.
func TestWaitingDaemonSeesItsBinaryReplaced(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "daleq")
	if err := os.WriteFile(exe, []byte("old version"), 0o755); err != nil {
		t.Fatal(err)
	}
	was, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	if binaryReplaced(exe, was) {
		t.Fatal("an untouched binary counts as replaced")
	}
	// An update writes the new binary beside the old one and renames it into place (on Windows after moving the
	// old one aside).
	if err := os.Rename(exe, exe+".old"); err != nil {
		t.Fatal(err)
	}
	if binaryReplaced(exe, was) {
		t.Fatal("a missing binary counts as replaced: there is nothing to start")
	}
	next := exe + ".new"
	if err := os.WriteFile(next, []byte("new version"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(next, was.ModTime(), was.ModTime()) // same size, same time: only the file itself differs
	if err := os.Rename(next, exe); err != nil {
		t.Fatal(err)
	}
	if !binaryReplaced(exe, was) {
		t.Fatal("a new file at the binary's path was not noticed")
	}
	if binaryReplaced(exe, nil) {
		t.Fatal("without knowing what it started from, a daemon must not restart")
	}
}
