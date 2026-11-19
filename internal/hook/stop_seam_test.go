//go:build !windows

package hook

import (
	"strings"
	"testing"

	"github.com/mr-wheelkers/daleq/internal/project"
)

// reuseOnProject is verifyProject with a task keyed on *.sh and the file named broken (reuse_on, #44).
func reuseOnProject(t *testing.T) string {
	t.Helper()
	dir := verifyProject(t, "[verify]\ntasks = [\"test\"]\n\n[tasks.test]\ncmd = \"sh check.sh\"\nreuse_on = [\"*.sh\", \"broke*\"]\n")
	writeIn(t, dir, "broker.txt", "") // so that broke* matches a file while the task passes
	return dir
}

// The verify gate with a task that carries reuse_on: repeated Stops are free, an edit outside the globs is free
// too, and an edit inside them runs the task again.
func TestStopReusesAResultKeyedOnReuseOn(t *testing.T) {
	cl := stopDaemon(t)
	dir := reuseOnProject(t)
	first := runTask(t, cl, dir, "test", true)
	if len(first.Request.ReuseOn) != 2 || first.Request.ReuseFallback != "" {
		t.Fatalf("the task's run is not keyed on its globs: %+v", first.Request)
	}
	for i := 0; i < 2; i++ {
		if _, raw := fire(t, cl, dir, stopCall{}); raw != "" {
			t.Fatalf("stop %d: want silence, got %s", i, raw)
		}
	}
	writeIn(t, dir, "README.md", "an edit outside the globs")
	if _, raw := fire(t, cl, dir, stopCall{}); raw != "" {
		t.Fatalf("after an edit outside the globs: want silence, got %s", raw)
	}
	if n := jobCount(t, cl); n != 1 {
		t.Fatalf("the task ran again without a change to the files it is keyed on: %d jobs", n)
	}
	writeIn(t, dir, "check.sh", checkScript+"# changed\n")
	if _, raw := fire(t, cl, dir, stopCall{}); raw != "" {
		t.Fatalf("after an edit inside the globs: want silence, got %s", raw)
	}
	if n := jobCount(t, cl); n != 2 {
		t.Fatalf("after an edit inside the globs: want 2 jobs, got %d", n)
	}
	if _, raw := fire(t, cl, dir, stopCall{}); raw != "" || jobCount(t, cl) != 2 {
		t.Fatalf("second stop after that edit: %q, %d jobs", raw, jobCount(t, cl))
	}
}

// A failed task with reuse_on is not run again while the files it is keyed on are as they were: the second Stop
// sees the same failed job, says so, and lets the agent go instead of running the failure a second and third time.
func TestStopDoesNotRerunAFailureKeyedOnReuseOn(t *testing.T) {
	cl := stopDaemon(t)
	dir := reuseOnProject(t)
	runTask(t, cl, dir, "test", true)
	writeIn(t, dir, "broken", "")
	out, _ := fire(t, cl, dir, stopCall{})
	if out.Decision != "block" || !strings.Contains(out.Reason, "test: failed (exit 1)") {
		t.Fatalf("first stop: %+v", out)
	}
	if n := jobCount(t, cl); n != 2 {
		t.Fatalf("first stop: want the passing run and the failing one, got %d jobs", n)
	}
	writeIn(t, dir, "README.md", "an edit outside the globs")
	out, _ = fire(t, cl, dir, stopCall{active: true})
	if out.Decision != "" || !strings.Contains(out.SystemMessage, "NOT verified") ||
		!strings.Contains(out.SystemMessage, "stopped again without changing anything") ||
		!strings.Contains(out.SystemMessage, "not run again: no file matching its reuse_on, *.sh, broke*, has changed since") {
		t.Fatalf("second stop: %+v", out)
	}
	if n := jobCount(t, cl); n != 2 {
		t.Fatalf("the failure was run again on unchanged files: %d jobs", n)
	}
	// Fixing it is a change to a file the key covers: the task runs again and passes.
	writeIn(t, dir, "broken", "not empty any more")
	writeIn(t, dir, "check.sh", "echo ok\n")
	if out, raw := fire(t, cl, dir, stopCall{}); raw != "" {
		t.Fatalf("after the fix: %+v", out)
	}
	if n := jobCount(t, cl); n != 3 {
		t.Fatalf("after the fix: want 3 jobs, got %d", n)
	}
}

// A [verify] that names a server, by ready_on or by a ready probe (#45), holds nobody: the user is told the
// project's settings are broken, nothing is submitted, and the stop goes through.
func TestStopDoesNotWaitOnAServerTask(t *testing.T) {
	cl := stopDaemon(t)
	for _, key := range []string{`ready_on = "listening"`, `ready_http = "http://localhost:3000/"`, `ready_tcp = "localhost:5432"`, `ready_cmd = "true"`} {
		dir := verifyProject(t, "[verify]\ntasks = [\"test\", \"serve\"]\n\n[tasks.test]\ncmd = \"sh check.sh\"\n\n[tasks.serve]\ncmd = \"sleep 600\"\nkind = \"io\"\n"+key+"\n")
		out, _ := fire(t, cl, dir, stopCall{})
		if out.Decision != "" || !strings.Contains(out.SystemMessage, "not checked, the project's settings are broken") ||
			!strings.Contains(out.SystemMessage, `"serve", which is a server`) {
			t.Errorf("%s: %+v", key, out)
		}
		if _, tasks, err := project.Verify(dir); err == nil || tasks != nil {
			t.Errorf("%s: Verify accepted it: %v", key, tasks)
		}
	}
	if n := jobCount(t, cl); n != 0 {
		t.Fatalf("a server task was started by the Stop hook: %d jobs", n)
	}
}
