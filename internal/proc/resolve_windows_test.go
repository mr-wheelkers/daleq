//go:build windows

package proc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bash on Windows is Git Bash, never the WSL launcher that comes first on PATH.
func TestResolveBashSkipsTheWSLLauncher(t *testing.T) {
	t.Setenv("DALEQ_BASH", "")
	t.Setenv("CLAUDE_CODE_GIT_BASH_PATH", "")
	got := Resolve("bash")
	if got != "" && isWSLLauncherDir(filepath.Dir(got)) {
		t.Fatalf("bash resolved to the WSL launcher %s", got)
	}
	if got == "" {
		t.Skip("no Git Bash on this machine")
	}
	t.Logf("bash = %s", got)
	c, err := ShellNamed("bash", `echo "$OSTYPE"`, true)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	if s := strings.TrimSpace(string(out)); s != "msys" && s != "cygwin" {
		t.Fatalf("not a Windows bash: OSTYPE=%q", s)
	}
}

func TestResolveBashHonoursDaleqBash(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "bash.exe")
	if err := os.WriteFile(fake, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DALEQ_BASH", fake)
	if got := Resolve("bash"); got != fake {
		t.Fatalf("got %s, want %s", got, fake)
	}
}

func TestWSLLauncherDirs(t *testing.T) {
	sys := os.Getenv("SystemRoot")
	for dir, want := range map[string]bool{
		filepath.Join(sys, "System32"):                                       true,
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Microsoft", "WindowsApps"): true,
		`C:\Program Files\Git\usr\bin`:                                       false,
	} {
		if isWSLLauncherDir(dir) != want {
			t.Errorf("%s: want %v", dir, want)
		}
	}
}
