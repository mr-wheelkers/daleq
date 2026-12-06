package main

import (
	"strings"
	"testing"
)

// An agent that waits for a job with a loop of its own must not be misled by what daleq prints: the state of a job
// is one word with --state, the list says when it leaves jobs out, and a submit names the command that waits.
func TestStatusStateIsOneWordAndTheExitCodeOfWait(t *testing.T) {
	cliDaemon(t)
	// The job prints the words a `status ID | grep running` loop looks for.
	code, out, errOut := runCLI(t, "submit", "--shell", "sh", "--key", "-", "--", "echo running 11 tests; echo failed")
	id := strings.TrimSpace(out)
	if code != 0 || id == "" {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if !strings.Contains(errOut, "to wait for it: daleq wait "+id) {
		t.Errorf("submit does not name the wait: %q", errOut)
	}
	if code, out, errOut := runCLI(t, "wait", id); code != 0 {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	_, full, _ := runCLI(t, "status", id)
	if !strings.Contains(full, "running 11 tests") {
		t.Fatalf("status no longer shows the output's end, so this test proves nothing:\n%s", full)
	}
	if code, out, _ := runCLI(t, "status", id, "--state"); code != 0 || out != "succeeded\n" {
		t.Errorf("--state of a success: exit %d, %q", code, out)
	}

	code, out, _ = runCLI(t, "submit", "--shell", "sh", "--key", "-", "--", "exit 3")
	bad := strings.TrimSpace(out)
	runCLI(t, "wait", bad)
	if code, out, _ := runCLI(t, "status", bad, "--state"); code != 1 || out != "failed\n" {
		t.Errorf("--state of a failure: exit %d, %q", code, out)
	}

	_, out, _ = runCLI(t, "submit", "--shell", "sh", "--key", "-", "--", "sleep 30")
	long := strings.TrimSpace(out)
	if code, out, _ := runCLI(t, "status", long, "--state"); code != 6 || (out != "running\n" && out != "queued\n") {
		t.Errorf("--state of a job under way: exit %d, %q", code, out)
	}
	runCLI(t, "cancel", long)
	runCLI(t, "wait", long)
	if code, out, _ := runCLI(t, "status", long, "--state"); code != 5 || out != "cancelled\n" {
		t.Errorf("--state of a cancelled job: exit %d, %q", code, out)
	}
	if code, _, errOut := runCLI(t, "status", "--state"); code != 64 {
		t.Errorf("--state without a job: exit %d, %q", code, errOut)
	}
}

func TestListSaysWhenItLeavesJobsOut(t *testing.T) {
	cliDaemon(t)
	var ids []string
	for _, word := range []string{"a", "b", "c"} {
		_, out, _ := runCLI(t, "submit", "--shell", "sh", "--key", "-", "--label", "kind-"+word, "--", "echo "+word)
		id := strings.TrimSpace(out)
		if code, _, errOut := runCLI(t, "wait", id); code != 0 {
			t.Fatalf("%d %q", code, errOut)
		}
		ids = append(ids, id)
	}
	_, out, _ := runCLI(t, "list", "--limit", "2")
	if strings.Contains(out, ids[0]) || !strings.Contains(out, ids[2]) ||
		!strings.Contains(out, "(1 older finished job not shown: daleq list --all") {
		t.Errorf("a short list:\n%s", out)
	}
	_, out, _ = runCLI(t, "list", "--limit", "1")
	if !strings.Contains(out, "(2 older finished jobs not shown") {
		t.Errorf("a shorter list:\n%s", out)
	}
	for _, args := range [][]string{{"list"}, {"list", "--all"}, {"list", "--limit", "3"}} {
		if _, out, _ := runCLI(t, args...); strings.Contains(out, "not shown") || !strings.Contains(out, ids[0]) {
			t.Errorf("%v lists every job and still says some are left out:\n%s", args, out)
		}
	}
	// With --label the count is of the jobs with that label.
	_, out, _ = runCLI(t, "list", "--label", "kind-", "--limit", "1")
	if !strings.Contains(out, "(2 older finished jobs not shown") {
		t.Errorf("a short list by label:\n%s", out)
	}
	if _, out, _ = runCLI(t, "list", "--label", "kind-a", "--limit", "1"); strings.Contains(out, "not shown") || !strings.Contains(out, ids[0]) {
		t.Errorf("a whole list by label:\n%s", out)
	}
}
