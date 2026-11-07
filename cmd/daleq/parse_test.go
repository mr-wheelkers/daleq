package main

import (
	"flag"
	"os/exec"
	"reflect"
	"runtime"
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

func TestJoinCommandQuotesArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cmd.exe quoting")
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"make test | tail -30"}, "make test | tail -30"}, // one argument: a shell command as written
		{[]string{"echo", "-n", "hi"}, "echo -n hi"},
		{[]string{"go", "test", "./...", "-run=TestX"}, "go test ./... -run=TestX"},
		{[]string{"grep", "a b", "f"}, "grep 'a b' f"},
		{[]string{"sh", "-c", `printf "[%s]\n" "$@"`, "x", "it's"}, `sh -c 'printf "[%s]\n" "$@"' x 'it'\''s'`},
		{[]string{"echo", ""}, "echo ''"},
	} {
		if got := joinCommand(c.args); got != c.want {
			t.Errorf("joinCommand(%q) = %s, want %s", c.args, got, c.want)
		}
	}
	out, err := exec.Command("/bin/sh", "-c", joinCommand([]string{"printf", "[%s]", "a b", "$HOME", "it's"})).Output()
	if err != nil || string(out) != "[a b][$HOME][it's]" {
		t.Fatalf("%q %v", out, err)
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
