package main

import (
	"flag"
	"reflect"
	"strings"
	"testing"
)

func TestParseStopsAtDoubleDash(t *testing.T) {
	for _, c := range []struct {
		args []string
		pos  []string
		wait bool
	}{
		{[]string{"--wait", "--", "echo", "-n", "hi"}, []string{"echo", "-n", "hi"}, true},
		{[]string{"--wait", "--", "echo", "hi", "-n"}, []string{"echo", "hi", "-n"}, true},
		{[]string{"--", "dotnet", "build", "-warnaserror", "--wait"}, []string{"dotnet", "build", "-warnaserror", "--wait"}, false},
		{[]string{"echo", "hi", "--wait"}, []string{"echo", "hi"}, true}, // flags between words still parse before a --
		{[]string{"echo", "--wait", "--", "-x"}, []string{"echo", "-x"}, true},
		{[]string{"--", "--"}, []string{"--"}, false},
	} {
		fs := flag.NewFlagSet("submit", flag.ContinueOnError)
		wait := fs.Bool("wait", false, "")
		pos, err := parse(fs, c.args)
		if err != nil || !reflect.DeepEqual(pos, c.pos) || *wait != c.wait {
			t.Errorf("parse(%q) = %q, wait=%v, %v; want %q, wait=%v", c.args, pos, *wait, err, c.pos, c.wait)
		}
	}
	fs := flag.NewFlagSet("submit", flag.ContinueOnError)
	if _, err := parse(fs, []string{"echo", "-n", "hi"}); err == nil || !strings.Contains(err.Error(), "after --") {
		t.Errorf("an unknown flag after the command should point at --: %v", err)
	}
}

func TestUnforwardedNamesOnlyRealVariables(t *testing.T) {
	mine := []string{"GODOT_BIN=/x/godot", "HOME=/u", "PWD=/w", "SHLVL=2", "CLAUDE_SESSION_ID=s", "TERM_PROGRAM=x",
		"PATH=/bin", "FOO=1", "BAR=2", "LC_ALL=C", "_=/usr/bin/env", "__CFBundleIdentifier=x"}
	got := unforwarded(mine, []string{"PATH", "FOO"}, map[string]string{"BAR": "2"})
	if !reflect.DeepEqual(got, []string{"GODOT_BIN"}) {
		t.Fatalf("unforwarded = %q", got)
	}
	if !passes([]string{"GODOT_*"}, "GODOT_BIN") || !passes([]string{"X"}, "X") || passes([]string{"X"}, "XY") {
		t.Fatal("passes")
	}
}

// Windows: Git Bash upper-cases names (SYSTEMROOT, COMSPEC) that a daemon started elsewhere has as SystemRoot,
// ComSpec; they are the same variables. Git Bash's own plumbing and the per-drive "=C:" entries are not reported.
func TestUnforwardedIgnoresCaseOnWindows(t *testing.T) {
	mine := []string{`SYSTEMROOT=C:\Windows`, `COMSPEC=C:\Windows\system32\cmd.exe`, `ProgramFiles=C:\PF`,
		"MSYSTEM=MINGW64", `EXEPATH=C:\Git\bin`, "PLINK_PROTOCOL=ssh", `=C:=C:\src`, "GODOT_BIN=x", "foo=1"}
	daemon := []string{"SystemRoot", "ComSpec", "PROGRAMFILES"}

	saved := envNamesFold
	defer func() { envNamesFold = saved }()
	envNamesFold = true
	if got := unforwarded(mine, daemon, map[string]string{"FOO": "1"}); !reflect.DeepEqual(got, []string{"GODOT_BIN"}) {
		t.Fatalf("windows: unforwarded = %q", got)
	}
	envNamesFold = false
	if got := unforwarded([]string{"Foo=1", "FOO=2"}, []string{"FOO"}, nil); !reflect.DeepEqual(got, []string{"Foo"}) {
		t.Fatalf("unix: names are case-sensitive: %q", got)
	}
}
