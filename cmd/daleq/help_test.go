package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCommandHelpPrintsThatCommandsUsage(t *testing.T) {
	for _, c := range []struct {
		args      []string
		want, not []string
	}{
		{[]string{"list", "--help"}, []string{"daleq list [--all]", "newest finished"}, []string{"daleq submit", "--kind"}},
		{[]string{"ls", "--all", "-h"}, []string{"daleq list [--all]"}, nil},
		{[]string{"submit", "-h"}, []string{"daleq submit [flags]", "--ready-on RE", "--summary RE"}, []string{"daleq init", "daleq list"}},
		{[]string{"run", "--help"}, []string{"daleq run TASK", "ARGS are appended", "--timeout SEC"}, []string{"daleq status"}},
		{[]string{"init", "--help"}, []string{"daleq init [DIR]", "rewrites an existing .daleq.toml"}, []string{"--kind"}},
		{[]string{"pools", "--help"}, []string{"daleq pools [--json]", "daleq pools reset"}, nil},
		{[]string{"lease", "--help"}, []string{"daleq lease POOL", "no slot free within --wait"}, []string{"daleq leases"}},
		{[]string{"prune", "--help"}, []string{"daleq prune"}, nil}, // printed, not run
		{[]string{"cluster", "--help"}, []string{"daleq cluster init"}, nil},
	} {
		var out, errb bytes.Buffer
		if code := run(c.args, &out, &errb); code != 0 || errb.Len() > 0 {
			t.Errorf("%q: exit %d, stderr %q", c.args, code, errb.String())
		}
		for _, w := range c.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%q: help lacks %q:\n%s", c.args, w, out.String())
			}
		}
		for _, n := range c.not {
			if strings.Contains(out.String(), n) {
				t.Errorf("%q: help has another command's %q:\n%s", c.args, n, out.String())
			}
		}
	}
}

func TestWantsHelpStopsAtDoubleDash(t *testing.T) {
	if wantsHelp([]string{"--wait", "--", "mytool", "--help"}) {
		t.Error("a --help of the job's command was taken as daleq's")
	}
	if !wantsHelp([]string{"--wait", "-h"}) {
		t.Error("-h not seen")
	}
}
