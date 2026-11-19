//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReuseOnIsVisibleWhereverItNarrowsTheKey(t *testing.T) {
	cliDaemon(t)
	dir := t.TempDir()
	write := func(name, text string) { os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644) }
	write("main.go", "package main\n")
	write("README.md", "v1\n")
	write(".daleq.toml", "[tasks.test]\ncmd = \"echo tested\"\nreuse_on = [\"**/*.go\"]\n")
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}
	flag := func(globs ...string) (string, string) {
		args := []string{"submit", "--cwd", dir, "--wait", "-q"}
		for _, g := range globs {
			args = append(args, "--reuse-on", g)
		}
		_, out, errOut := runCLI(t, append(args, "--", "echo ran")...)
		return out, errOut
	}
	if out, errOut := flag("**/*.go"); strings.Contains(out, "REUSED") || strings.Contains(errOut, "warning") {
		t.Fatalf("first run: %q %q", out, errOut)
	}
	write("README.md", "v2\n")
	out, _ := flag("**/*.go")
	if !strings.Contains(out, "REUSED") || !strings.Contains(out, "files matching **/*.go (reuse_on: no other file was compared)") {
		t.Fatalf("a reused result must name the globs its key covered: %q", out)
	}
	write("main.go", "package main // edited\n")
	if out, _ := flag("**/*.go"); strings.Contains(out, "REUSED") {
		t.Fatalf("an edited .go file must run it again: %q", out)
	}

	// A glob that matches nothing: a warning, the whole tree, and a REUSED line that does not claim globs.
	out, errOut := flag("**/*.go", "go.sum")
	if strings.Contains(out, "REUSED") || !strings.Contains(errOut, `warning: reuse_on "go.sum" matches no file`) || !strings.Contains(errOut, "the key covers the whole tree") {
		t.Fatalf("fallback must be said: %q %q", out, errOut)
	}
	if out, errOut = flag("**/*.go", "go.sum"); !strings.Contains(out, "on the same tree") || strings.Contains(out, "files matching") || !strings.Contains(errOut, "the key covers the whole tree") {
		t.Fatalf("reused after a fallback: %q %q", out, errOut)
	}
	write("README.md", "v3\n")
	if out, _ := flag("**/*.go", "go.sum"); strings.Contains(out, "REUSED") {
		t.Fatalf("after a fallback any edit runs it again: %q", out)
	}

	// A task of .daleq.toml that narrows its key says so on every submit, since the caller did not ask for it.
	note := "task test: its result is reused while the files matching **/*.go are unchanged (reuse_on)"
	if _, out, errOut := runCLI(t, "run", "test", "--cwd", dir, "-q"); strings.Contains(out, "REUSED") || !strings.Contains(errOut, note) {
		t.Fatalf("task, first run: %q %q", out, errOut)
	}
	write("README.md", "v4\n")
	if _, out, errOut := runCLI(t, "run", "test", "--cwd", dir, "-q"); !strings.Contains(out, "REUSED") || !strings.Contains(out, "files matching **/*.go") || !strings.Contains(errOut, note) {
		t.Fatalf("task, reused: %q %q", out, errOut)
	}
	// -qq drops the note, never the globs of a reused result.
	if _, out, errOut := runCLI(t, "run", "test", "--cwd", dir, "-qq"); !strings.Contains(out, "files matching **/*.go") || strings.Contains(errOut, note) {
		t.Fatalf("task, -qq: %q %q", out, errOut)
	}
	// The caller's own globs win over the task's.
	if _, out, errOut := runCLI(t, "run", "test", "--cwd", dir, "-q", "--reuse-on", "**"); strings.Contains(out, "REUSED") || strings.Contains(errOut, note) {
		t.Fatalf("task with --reuse-on: %q %q", out, errOut)
	}
}
