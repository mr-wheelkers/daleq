//go:build windows

package store

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/proc"
)

// %TEMP% is not virtualized, even for processes started by a packaged app, so a home there is nothing to report.
func TestVirtualizedTemp(t *testing.T) {
	dir := t.TempDir()
	if v, ok := Virtualized(filepath.Join(dir, "not", "yet")); ok {
		t.Fatal(v)
	}
	final, err := finalPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(filepath.Clean(final), filepath.Clean(dir)) {
		// 8.3 names (RUNNER~1) differ but still name the same folder
		if fi1, _ := os.Stat(final); fi1 == nil {
			t.Fatalf("final path %s of %s does not exist", final, dir)
		}
	}
	if _, ok := socketUnderAppData(filepath.Join(dir, "daleq.sock")); ok {
		t.Fatal("a socket in TEMP counted as under AppData")
	}
}

func TestExplainSocketErrorWindows(t *testing.T) {
	t.Setenv("DALEQ_SOCKET", "")
	refused := &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", wsaeinval)}
	err := Paths{Root: t.TempDir()}.ExplainSocketError(refused)
	if !strings.Contains(err.Error(), "DALEQ_HOME") || !strings.Contains(err.Error(), "packaged app") || !isInvalidSocketArg(err) {
		t.Fatal(err)
	}

	t.Setenv("DALEQ_SOCKET", filepath.Join(localAppData(), "daleq-test", "daleq.sock"))
	err = Paths{Root: t.TempDir()}.ExplainSocketError(os.ErrNotExist)
	if !strings.Contains(err.Error(), "under") || !strings.Contains(err.Error(), "outside AppData") {
		t.Fatal(err)
	}
}

func TestDefaultRootWindows(t *testing.T) {
	t.Setenv("DALEQ_HOME", "")
	profile := t.TempDir()
	t.Setenv("USERPROFILE", profile)
	t.Setenv("LOCALAPPDATA", filepath.Join(profile, "AppData", "Local"))
	if got := DefaultRoot(); got != filepath.Join(profile, ".daleq") {
		t.Fatal(got)
	}
	legacy := filepath.Join(profile, "AppData", "Local", "daleq")
	if err := os.MkdirAll(filepath.Join(legacy, "jobs", "j1"), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(legacy, "home.id"), []byte("abc\n"), 0o600)
	os.WriteFile(filepath.Join(legacy, serviceLauncher), []byte("@echo off\r\n"), 0o644)
	if got := DefaultRoot(); got != legacy {
		t.Fatalf("an existing home in the old place is used until it moves: %s", got)
	}

	// A supervisor still running in it: nothing moves.
	release, err := proc.HoldLock(Paths{Root: legacy}.SupervisorLock("j1"))
	if err != nil {
		t.Fatal(err)
	}
	if from, _, err := MigrateLegacyHome(); from != "" || err != nil {
		t.Fatal(from, err)
	}
	release()

	from, to, err := MigrateLegacyHome()
	if err != nil || from != legacy || to != filepath.Join(profile, ".daleq") {
		t.Fatal(from, to, err)
	}
	if b, _ := os.ReadFile(filepath.Join(to, "home.id")); string(b) != "abc\n" {
		t.Fatalf("home.id not moved: %q", b)
	}
	if DefaultRoot() != to {
		t.Fatal(DefaultRoot())
	}
	if !LegacyLauncherOnly() {
		t.Fatal("the scheduled task's launcher should stay where the task looks for it")
	}
	if from, _, _ := MigrateLegacyHome(); from != "" {
		t.Fatal("moved twice")
	}
}
