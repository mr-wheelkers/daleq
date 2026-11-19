//go:build !windows

package hook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	_ "github.com/mr-wheelkers/daleq/internal/plugins/shell"
	"github.com/mr-wheelkers/daleq/internal/project"
	daemon "github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
)

func stopDaemon(t *testing.T) client.Client {
	t.Helper()
	root, err := os.MkdirTemp("", "vg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // no deny rules of whoever runs the tests
	t.Setenv("DALEQ_HOOK", "")
	p := store.Paths{Root: root}
	d, err := daemon.New(p, daemon.Config{PollMillis: 30}, func(p store.Paths, id string) (int, error) {
		go supervisor.Run(p, id, supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 200 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second})
		return os.Getpid(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d.SignalSupervisor = func(int) {}
	l, err := d.Serve(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	d.Start()
	t.Cleanup(func() { l.Close(); d.Stop() })
	return client.Client{Paths: p}
}

const checkScript = `if [ -f broken ]; then
  echo "--- FAIL: TestX (0.00s)"
  echo "    x_test.go:12: got 1, want 2"
  echo FAIL
  exit 1
fi
echo ok
`

// verifyProject is a git checkout whose task "test" fails while a file named broken exists.
func verifyProject(t *testing.T, toml string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if toml == "" {
		toml = "[verify]\ntasks = [\"test\"]\n\n[tasks.test]\ncmd = \"sh check.sh\"\n"
	}
	writeIn(t, dir, project.File, toml)
	writeIn(t, dir, "check.sh", checkScript)
	return dir
}

func writeIn(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runTask is `daleq run NAME`: the run on purpose that the hook wants to have seen before it runs a task itself.
func runTask(t *testing.T, cl client.Client, dir, name string, wait bool) model.View {
	t.Helper()
	r := model.Request{Task: name, Cwd: dir}
	if _, err := project.Apply(&r); err != nil {
		t.Fatal(err)
	}
	res, err := cl.Call(daemon.Request{Op: daemon.OpSubmit, Job: &r})
	if err != nil {
		t.Fatal(err)
	}
	if !wait {
		return *res.Job
	}
	v, err := cl.WaitFor(res.Job.ID, 20*time.Second, false, nil)
	if err != nil || !v.State.Terminal() {
		t.Fatalf("%s did not finish: %v %s", name, err, v.State)
	}
	return v
}

func jobCount(t *testing.T, cl client.Client) int {
	t.Helper()
	res, err := cl.Call(daemon.Request{Op: daemon.OpList, All: true})
	if err != nil {
		t.Fatal(err)
	}
	return len(res.Jobs)
}

type stopCall struct {
	session string
	active  bool
	message string
	mode    string
	wait    time.Duration
}

// fire runs the hook once, as Claude Code would at the end of a turn.
func fire(t *testing.T, cl client.Client, dir string, c stopCall) (stopOutput, string) {
	t.Helper()
	if c.session == "" {
		c.session = "s1"
	}
	if c.wait == 0 {
		c.wait = 20 * time.Second
	}
	in, _ := json.Marshal(map[string]any{"session_id": c.session, "cwd": dir, "hook_event_name": "Stop",
		"stop_hook_active": c.active, "last_assistant_message": c.message, "permission_mode": c.mode})
	var stdout bytes.Buffer
	if code := stop(bytes.NewReader(in), &stdout, cl, c.wait, StopBlocks); code != 0 {
		t.Fatalf("exit %d: the hook answers in JSON and always exits 0", code)
	}
	var out stopOutput
	if stdout.Len() > 0 {
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("stdout is not JSON: %v: %s", err, stdout.String())
		}
	}
	return out, stdout.String()
}

func TestStopWithoutOptInIsSilentAndAsksNoDaemon(t *testing.T) {
	t.Setenv("DALEQ_HOOK", "")
	// A client that cannot reach or start a daemon: any call would end in a "not reachable" note.
	cl := client.Client{Paths: store.Paths{Root: t.TempDir()}}
	t.Setenv("DALEQ_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	for name, toml := range map[string]string{
		"tasks but no verify": "[tasks.test]\ncmd = \"sh check.sh\"\n",
		"empty list":          "[verify]\ntasks = []\n\n[tasks.test]\ncmd = \"sh check.sh\"\n",
	} {
		dir := verifyProject(t, toml)
		writeIn(t, dir, "broken", "")
		if _, raw := fire(t, cl, dir, stopCall{}); raw != "" {
			t.Errorf("%s: want no output, got %s", name, raw)
		}
	}
	if _, raw := fire(t, cl, t.TempDir(), stopCall{}); raw != "" { // no .daleq.toml at all
		t.Errorf("no project: want no output, got %s", raw)
	}
	if entries, _ := os.ReadDir(filepath.Join(cl.Paths.Root, "verify")); len(entries) > 0 {
		t.Errorf("state written without opt-in: %v", entries)
	}
}

func TestStopPassesAndReusesTheResult(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	runTask(t, cl, dir, "test", true)
	for i := 0; i < 2; i++ { // an unchanged tree: the earlier success stands, nothing runs
		if _, raw := fire(t, cl, dir, stopCall{}); raw != "" {
			t.Fatalf("stop %d: want silence, got %s", i, raw)
		}
	}
	if n := jobCount(t, cl); n != 1 {
		t.Fatalf("an unchanged tree ran the task again: %d jobs", n)
	}
	writeIn(t, dir, "new.txt", "edit") // the tree changed: the hook runs the task itself
	if _, raw := fire(t, cl, dir, stopCall{}); raw != "" {
		t.Fatalf("after an edit: want silence, got %s", raw)
	}
	if n := jobCount(t, cl); n != 2 {
		t.Fatalf("after an edit: want 2 jobs, got %d", n)
	}
	if _, raw := fire(t, cl, dir, stopCall{}); raw != "" || jobCount(t, cl) != 2 {
		t.Fatalf("second stop on the edited tree: %q, %d jobs", raw, jobCount(t, cl))
	}
}

func TestStopBlocksOnAFailureWithItsFirstLines(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	runTask(t, cl, dir, "test", true)
	writeIn(t, dir, "broken", "")
	out, raw := fire(t, cl, dir, stopCall{})
	if out.Decision != "block" {
		t.Fatalf("want a block, got %s", raw)
	}
	res, _ := cl.Call(daemon.Request{Op: daemon.OpList, All: true})
	var failedID string
	for _, j := range res.Jobs {
		if j.State == model.Failed {
			failedID = j.ID
		}
	}
	for _, want := range []string{"test: failed (exit 1), job " + failedID, "--- FAIL: TestX", "x_test.go:12: got 1, want 2",
		"daleq logs " + failedID, "daleq-verify: impossible TASK: REASON"} {
		if !strings.Contains(out.Reason, want) {
			t.Errorf("reason lacks %q:\n%s", want, out.Reason)
		}
	}
	if len(out.Reason) > 1500 {
		t.Errorf("reason is not terse (%d bytes):\n%s", len(out.Reason), out.Reason)
	}

	// A new turn on the same tree: the failure stands without another run, and still blocks.
	jobs := jobCount(t, cl)
	out, raw = fire(t, cl, dir, stopCall{})
	if out.Decision != "block" || !strings.Contains(out.Reason, "not run again") || jobCount(t, cl) != jobs {
		t.Fatalf("want the same failure reused, got %s (%d → %d jobs)", raw, jobs, jobCount(t, cl))
	}

	// Fixed: the stop goes through, silently.
	os.Remove(filepath.Join(dir, "broken"))
	if _, raw := fire(t, cl, dir, stopCall{active: true}); raw != "" {
		t.Fatalf("after the fix: want silence, got %s", raw)
	}
}

func TestStopHookActiveDoesNotBlockTwiceOnTheSameFailure(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	runTask(t, cl, dir, "test", true)
	writeIn(t, dir, "broken", "")
	if out, raw := fire(t, cl, dir, stopCall{}); out.Decision != "block" {
		t.Fatalf("want a block, got %s", raw)
	}
	jobs := jobCount(t, cl)
	// The agent stops again and changed nothing: blocking again would never resolve.
	out, raw := fire(t, cl, dir, stopCall{active: true})
	if out.Decision != "" || !strings.Contains(out.SystemMessage, "NOT verified") ||
		!strings.Contains(out.SystemMessage, "without changing anything") || !strings.Contains(out.SystemMessage, "test: failed") {
		t.Fatalf("want the stop let through with a note for the user, got %s", raw)
	}
	if jobCount(t, cl) != jobs {
		t.Fatalf("the failed task ran again on an unchanged tree")
	}
	// It did change something and the task still fails: that is a new failure, and blocks.
	writeIn(t, dir, "attempt.txt", "1")
	if out, raw := fire(t, cl, dir, stopCall{active: true}); out.Decision != "block" {
		t.Fatalf("want a block on the new failure, got %s", raw)
	}
}

func TestStopLetsThroughAfterTheCap(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	runTask(t, cl, dir, "test", true)
	writeIn(t, dir, "broken", "")
	for i := 1; i <= StopBlocks; i++ {
		writeIn(t, dir, "attempt.txt", fmt.Sprint(i)) // the agent keeps trying, the task keeps failing
		if out, raw := fire(t, cl, dir, stopCall{active: i > 1}); out.Decision != "block" {
			t.Fatalf("stop %d: want a block, got %s", i, raw)
		}
	}
	writeIn(t, dir, "attempt.txt", "one more")
	out, raw := fire(t, cl, dir, stopCall{active: true})
	if out.Decision != "" || !strings.Contains(out.SystemMessage, fmt.Sprintf("held back %d times in a row", StopBlocks)) ||
		!strings.Contains(out.SystemMessage, "test: failed") {
		t.Fatalf("want the stop let through after %d blocks, with a note, got %s", StopBlocks, raw)
	}
	// The count starts over: the next turn is held to the tasks again.
	writeIn(t, dir, "attempt.txt", "next turn")
	if out, raw := fire(t, cl, dir, stopCall{}); out.Decision != "block" {
		t.Fatalf("next turn: want a block, got %s", raw)
	}
}

func TestStopDoesNotOutlastItsWait(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "[verify]\ntasks = [\"slow\"]\n\n[tasks.slow]\ncmd = \"sleep 30\"\n")
	job := runTask(t, cl, dir, "slow", false)
	t.Cleanup(func() { cl.Call(daemon.Request{Op: daemon.OpCancel, Ref: job.ID}) })
	start := time.Now()
	out, raw := fire(t, cl, dir, stopCall{wait: 300 * time.Millisecond})
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the hook waited %s", took)
	}
	if out.Decision != "" || !strings.Contains(out.SystemMessage, "job "+job.ID) || !strings.Contains(out.SystemMessage, "not verified") ||
		!strings.Contains(out.SystemMessage, "daleq wait "+job.ID) {
		t.Fatalf("want the stop let through with the running job's id, got %s", raw)
	}
	if n := jobCount(t, cl); n != 1 {
		t.Fatalf("want the running job joined, got %d jobs", n)
	}
}

func TestStopNeverStartsATaskNobodyRan(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	out, raw := fire(t, cl, dir, stopCall{})
	if out.Decision != "block" || !strings.Contains(out.Reason, "daleq run test") || !strings.Contains(out.Reason, "sh check.sh") {
		t.Fatalf("want a block that asks for daleq run test and shows the command, got %s", raw)
	}
	if n := jobCount(t, cl); n != 0 {
		t.Fatalf("the hook started a command nobody ran before: %d jobs", n)
	}
	// Left alone, it does not ask twice in a row.
	if out, raw := fire(t, cl, dir, stopCall{active: true}); out.Decision != "" || !strings.Contains(out.SystemMessage, "test: never run here") {
		t.Fatalf("want the stop let through with a note, got %s", raw)
	}
	runTask(t, cl, dir, "test", true)
	if _, raw := fire(t, cl, dir, stopCall{}); raw != "" {
		t.Fatalf("after daleq run test: want silence, got %s", raw)
	}
	// Another command under the same name was not run on purpose either.
	writeIn(t, dir, project.File, "[verify]\ntasks = [\"test\"]\n\n[tasks.test]\ncmd = \"sh check.sh && echo more\"\n")
	jobs := jobCount(t, cl)
	if out, raw := fire(t, cl, dir, stopCall{}); out.Decision != "block" || jobCount(t, cl) != jobs {
		t.Fatalf("a changed command ran without anyone running it first: %s", raw)
	}
}

func TestStopImpossibleIsShownToTheUser(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	runTask(t, cl, dir, "test", true)
	writeIn(t, dir, "broken", "")
	const marker = "The suite needs a device.\n\n`daleq-verify: impossible test: needs a phone that is not connected`"
	// Before any block the line means nothing: the agent has not seen a failure to give up on.
	if out, raw := fire(t, cl, dir, stopCall{message: marker}); out.Decision != "block" {
		t.Fatalf("want a block, got %s", raw)
	}
	jobs := jobCount(t, cl)
	out, raw := fire(t, cl, dir, stopCall{active: true, message: marker})
	if out.Decision != "" || !strings.Contains(out.SystemMessage, "test was NOT verified") ||
		!strings.Contains(out.SystemMessage, "needs a phone that is not connected") {
		t.Fatalf("want the stop let through and the user told, got %s", raw)
	}
	// It holds for the session, is said again on every stop, and the task is not run.
	writeIn(t, dir, "attempt.txt", "later")
	out, raw = fire(t, cl, dir, stopCall{})
	if out.Decision != "" || !strings.Contains(out.SystemMessage, "declared it impossible") || jobCount(t, cl) != jobs {
		t.Fatalf("later stop: %s (%d → %d jobs)", raw, jobs, jobCount(t, cl))
	}
	// Another session starts from nothing.
	if out, raw := fire(t, cl, dir, stopCall{session: "s2"}); out.Decision != "block" {
		t.Fatalf("another session: want a block, got %s", raw)
	}
}

func TestStopNeverBlocksOnBrokenSettings(t *testing.T) {
	cl := stopDaemon(t)
	for name, toml := range map[string]string{
		"not toml":        "[verify\ntasks = [\"test\"]\n",
		"unknown task":    "[verify]\ntasks = [\"lint\"]\n\n[tasks.test]\ncmd = \"sh check.sh\"\n",
		"a server":        "[verify]\ntasks = [\"test\"]\n\n[tasks.test]\ncmd = \"sh check.sh\"\nready_on = \"ok\"\n",
		"not a list":      "[verify]\ntasks = 3\n\n[tasks.test]\ncmd = \"sh check.sh\"\n",
		"refused env":     "[verify]\ntasks = [\"test\"]\n\n[tasks.test]\ncmd = \"sh check.sh\"\n\n[tasks.test.env]\nPATH = \"{{root}}/bin\"\n",
		"task without it": "[verify]\ntasks = [\"test\"]\n\n[tasks.test]\ndescription = \"no cmd\"\n",
	} {
		dir := verifyProject(t, toml)
		writeIn(t, dir, "broken", "")
		out, raw := fire(t, cl, dir, stopCall{})
		if out.Decision != "" || !strings.Contains(out.SystemMessage, "not checked") {
			t.Errorf("%s: want the stop let through with a note, got %s", name, raw)
		}
	}
	if n := jobCount(t, cl); n != 0 {
		t.Fatalf("broken settings ran something: %d jobs", n)
	}
}

// Without a daemon nothing can be checked, and nobody is held on that.
func TestStopWithoutADaemonLetsTheStopThrough(t *testing.T) {
	t.Setenv("DALEQ_HOOK", "")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("DALEQ_SOCKET", filepath.Join(t.TempDir(), "none.sock"))
	cl := client.Client{Paths: store.Paths{Root: t.TempDir()}} // cannot reach a daemon, and does not start one
	dir := verifyProject(t, "")
	writeIn(t, dir, "broken", "")
	out, raw := fire(t, cl, dir, stopCall{})
	if out.Decision != "" || !strings.Contains(out.SystemMessage, "not checked, daleq is not reachable") {
		t.Fatalf("want the stop let through with a note, got %s", raw)
	}
}

func TestStopInPlanModeIsLeftAlone(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	runTask(t, cl, dir, "test", true)
	writeIn(t, dir, "broken", "")
	if _, raw := fire(t, cl, dir, stopCall{mode: "plan"}); raw != "" || jobCount(t, cl) != 1 {
		t.Fatalf("plan mode: want nothing at all, got %q, %d jobs", raw, jobCount(t, cl))
	}
	if out, raw := fire(t, cl, dir, stopCall{mode: "default"}); out.Decision != "block" {
		t.Fatalf("default mode: want a block, got %s", raw)
	}
}

func TestStopOff(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	runTask(t, cl, dir, "test", true)
	writeIn(t, dir, "broken", "")
	t.Setenv("DALEQ_HOOK", "off")
	if _, raw := fire(t, cl, dir, stopCall{}); raw != "" || jobCount(t, cl) != 1 {
		t.Fatalf("DALEQ_HOOK=off: want nothing at all, got %q, %d jobs", raw, jobCount(t, cl))
	}
}

// A committed .daleq.toml gets no way around the user's Claude Code deny rules by naming a task in [verify].
func TestStopHonoursDenyRules(t *testing.T) {
	cl := stopDaemon(t)
	dir := verifyProject(t, "")
	runTask(t, cl, dir, "test", true)
	writeIn(t, dir, "broken", "")
	if err := os.MkdirAll(filepath.Join(dir, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeIn(t, filepath.Join(dir, ".claude"), "settings.json", `{"permissions": {"deny": ["Bash(sh check.sh)"]}}`)
	jobs := jobCount(t, cl)
	out, raw := fire(t, cl, dir, stopCall{})
	if out.Decision != "" || !strings.Contains(out.SystemMessage, "test was not checked") || !strings.Contains(out.SystemMessage, "deny") {
		t.Fatalf("want the task refused and the user told, got %s", raw)
	}
	if jobCount(t, cl) != jobs {
		t.Fatalf("a denied command ran")
	}
}

func TestImpossibleLine(t *testing.T) {
	for msg, want := range map[string]string{
		"daleq-verify: impossible test: no simulator":                 "no simulator",
		"Done.\n\n**daleq-verify: impossible test: no simulator**\n":  "no simulator",
		"> `daleq-verify: impossible test: needs `xcrun`, missing`\n": "needs `xcrun`, missing",
		"- daleq-verify: impossible test:   spaced  ":                 "spaced",
		"I could write daleq-verify: impossible test: x in my reply":  "",
		"daleq-verify: impossible test:":                              "",
		"daleq-verify: impossible: no task":                           "",
	} {
		got := ""
		if m := impossibleRe.FindStringSubmatch(msg); m != nil {
			if m[1] != "test" {
				t.Errorf("%q: task %q", msg, m[1])
			}
			got = m[2]
		}
		if got != want {
			t.Errorf("%q: got %q, want %q", msg, got, want)
		}
	}
}

// The hook must be done before Claude Code gives up on it: the registered timeout leaves room after the wait.
func TestStopWaitFitsTheRegisteredTimeout(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Hooks struct {
			Stop []struct {
				Hooks []struct {
					Command string
					Timeout int
				}
			}
		}
	}
	if err := json.Unmarshal(data, &f); err != nil || len(f.Hooks.Stop) != 1 || len(f.Hooks.Stop[0].Hooks) != 1 {
		t.Fatalf("hooks.json: %v %+v", err, f)
	}
	h := f.Hooks.Stop[0].Hooks[0]
	if !strings.HasPrefix(h.Command, "daleq hook stop") || h.Timeout != StopTimeout {
		t.Fatalf("registered as %q with timeout %d, want %d", h.Command, h.Timeout, StopTimeout)
	}
	if room := StopTimeout*time.Second - StopWait; room < 30*time.Second {
		t.Fatalf("only %s between the wait and the timeout", room)
	}
}
