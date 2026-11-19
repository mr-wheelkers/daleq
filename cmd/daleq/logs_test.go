//go:build !windows

package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/store"
)

func TestLogsTimeWindowAndContextCLI(t *testing.T) {
	cliDaemon(t)
	_, out, _ := runCLI(t, "submit", "--cwd", t.TempDir(), "--key", "-", "--", "echo early; sleep 1.2; echo late")
	id := strings.TrimSpace(out)
	if code, _, errOut := runCLI(t, "wait", id, "-q"); code != 0 {
		t.Fatalf("%d %q", code, errOut)
	}
	paths := store.Paths{Root: os.Getenv("DALEQ_HOME")}
	stamps, ok := paths.LogStamps(id)
	if !ok || len(stamps) != 2 {
		t.Fatalf("%v %v", ok, stamps)
	}
	early, late := time.Unix(stamps[0].Sec, 0).Format(time.RFC3339), time.Unix(stamps[1].Sec, 0).UTC().Format(time.RFC3339)
	for _, c := range []struct {
		args []string
		code int
		out  string
		err  string
	}{
		{[]string{"--since", late}, 0, "late\n", ""},
		{[]string{"--until", early}, 0, "early\n", ""},
		{[]string{"--since", "-1h"}, 0, "early\nlate\n", ""}, // a value that starts with a dash
		{[]string{"--since", "+0s", "--until", "0s", "--tail", "1"}, 0, "late\n", ""},
		{[]string{"--until", "1h"}, 0, "", ""},
		{[]string{"--grep", "late", "-B", "1"}, 0, "0- early\n6: late\n", ""},
		{[]string{"--grep", "early", "-A", "3"}, 0, "0: early\n6- late\n", ""},
		{[]string{"--grep", "early", "--context", "1", "--until", early}, 0, "0: early\n", ""},
		{[]string{"--grep", "a", "--since", late, "-C", "1"}, 0, "6: late\n", ""},
		{[]string{"--grep", "early", "--since", late}, 1, "", ""}, // like grep: nothing matched
		{[]string{"-C", "1"}, 64, "", "usage: daleq logs REF"},
		{[]string{"--grep", "late", "-C", "500"}, 64, "", "context is 0 to 100 lines"},
		{[]string{"--since", "soon"}, 64, "", `cannot read "soon"`},
		{[]string{"--since", late, "--until", early}, 64, "", "is after until"},
	} {
		code, out, errOut := runCLI(t, append([]string{"logs", id}, c.args...)...)
		if code != c.code || out != c.out || !strings.Contains(errOut, c.err) || (c.err == "" && errOut != "") {
			t.Errorf("logs %q: exit %d, out %q, stderr %q", c.args, code, out, errOut)
		}
	}
	// A job from before the index: the window is refused with the reason; the rest still reads it.
	if err := os.Remove(paths.LogIndex(id)); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := runCLI(t, "logs", id, "--since", "2m"); code != 64 || out != "" || !strings.Contains(errOut, "has no times") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if code, out, _ := runCLI(t, "logs", id, "--grep", "late", "-C", "1"); code != 0 || out != "0- early\n6: late\n" {
		t.Fatalf("%d %q", code, out)
	}
	if code, out, _ := runCLI(t, "logs", "--help"); code != 0 || !strings.Contains(out, "--since, --until") || !strings.Contains(out, "-C, -B, -A N") {
		t.Fatalf("%d %q", code, out)
	}
}
