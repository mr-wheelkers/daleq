//go:build windows

package proc

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The test binary doubles as the long-lived processes of a tree: with DALEQ_PROC_HELPER=<dir>, `test.exe role=X`
// writes its pid to <dir>\X.pid and sleeps. With DALEQ_PROC_HELPER_IGNORE=1 it ignores CTRL_BREAK; otherwise, on
// CTRL_BREAK it writes <dir>\X.break and exits, which proves the graceful path was taken.
func TestMain(m *testing.M) {
	if dir := os.Getenv("DALEQ_PROC_HELPER"); dir != "" {
		helper(dir)
		return
	}
	os.Exit(m.Run())
}

func helper(dir string) {
	role := "bg"
	if a := os.Args[len(os.Args)-1]; strings.HasPrefix(a, "role=") {
		role = strings.TrimPrefix(a, "role=")
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt) // (signal.Ignore would not do: Windows then ends the process anyway)
	_ = os.WriteFile(filepath.Join(dir, role+".pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	end := time.After(60 * time.Second)
	for {
		select {
		case <-sigs:
			_ = os.WriteFile(filepath.Join(dir, role+".break"), nil, 0o644)
			if os.Getenv("DALEQ_PROC_HELPER_IGNORE") != "1" {
				os.Exit(3)
			}
		case <-end:
			os.Exit(0)
		}
	}
}

// tree starts `cmd /c start /b <helper role=bg> & <rest>` as a group: the helper is a grandchild of the command,
// in a process group of its own (start /b makes one).
func tree(t *testing.T, ignoreBreak bool, rest string, stdout io.Writer) (c *exec.Cmd, dir string) {
	t.Helper()
	dir = t.TempDir()
	c = Shell(fmt.Sprintf(`start /b "" "%s" role=bg & %s`, mustExe(t), rest))
	c.Env = append(os.Environ(), "DALEQ_PROC_HELPER="+dir)
	if ignoreBreak {
		c.Env = append(c.Env, "DALEQ_PROC_HELPER_IGNORE=1")
	}
	c.Stdout, c.Stderr = stdout, stdout
	NewGroup(c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if err := Started(c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Kill(c.Process.Pid) })
	return c, dir
}

// fgHelper is the `rest` of a tree that runs a helper in the command's own process group.
func fgHelper(t *testing.T) string { return `"` + mustExe(t) + `" role=fg` }

// helperPid waits for the helper with that role to report its pid.
func helperPid(t *testing.T, dir, role string) int {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(dir, role+".pid")); err == nil && len(b) > 0 {
			pid, err := strconv.Atoi(string(b))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
	}
	t.Fatalf("helper %s never started", role)
	return 0
}

func sawBreak(dir, role string) bool {
	_, err := os.Stat(filepath.Join(dir, role+".break"))
	return err == nil
}

func waitGone(t *testing.T, root int, pids []int, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < within {
		alive := GroupAlive(root)
		for _, p := range pids {
			alive = alive || Alive(p)
		}
		if !alive {
			return time.Since(start)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("tree of %d (pids %v) still alive after %s", root, pids, within)
	return 0
}

func waitExit(t *testing.T, c *exec.Cmd, within time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case <-done:
	case <-time.After(within):
		t.Fatalf("cmd.Wait did not return within %s", within)
	}
}

func TestConsoleMode(t *testing.T) {
	t.Logf("test process has a console: %v; in a job: %v; break away allowed: %v", hasConsole(), inJob(windows.CurrentProcess()), canBreakAway())
}

func TestKillTakesTheWholeTree(t *testing.T) {
	c, dir := tree(t, true, "ping -n 60 127.0.0.1 >nul", nil)
	root := c.Process.Pid
	gc := helperPid(t, dir, "bg")
	if !GroupAlive(root) || !Alive(gc) {
		t.Fatalf("GroupAlive=%v grandchild alive=%v before the kill", GroupAlive(root), Alive(gc))
	}
	if !inOurJob(t, root, gc) {
		t.Fatal("the grandchild is not in the command's job")
	}
	Kill(root)
	d := waitGone(t, root, []int{root, gc}, 3*time.Second)
	waitExit(t, c, 3*time.Second)
	t.Logf("tree gone %s after Kill", d)
	if GroupAlive(root) {
		t.Fatal("GroupAlive after the kill")
	}
}

func TestTerminateIsGraceful(t *testing.T) {
	c, dir := tree(t, false, fgHelper(t), nil)
	root := c.Process.Pid
	fg, bg := helperPid(t, dir, "fg"), helperPid(t, dir, "bg")
	Terminate(root)
	if hasConsole() {
		// Sharing our console, only the command's own process group can get CTRL_BREAK; the start /b helper is
		// left for the Kill that follows the grace period.
		waitGone(t, -1, []int{fg}, 3*time.Second)
		if !sawBreak(dir, "fg") {
			t.Fatal("the command's helper did not see CTRL_BREAK")
		}
		waitExit(t, c, 3*time.Second)
		Kill(root)
		waitGone(t, root, []int{bg}, 2*time.Second)
		return
	}
	d := waitGone(t, root, []int{fg, bg}, 3*time.Second) // no Kill: CTRL_BREAK alone must end it
	waitExit(t, c, 3*time.Second)
	if !sawBreak(dir, "fg") || !sawBreak(dir, "bg") {
		t.Fatalf("CTRL_BREAK seen: fg %v, bg (other process group) %v", sawBreak(dir, "fg"), sawBreak(dir, "bg"))
	}
	t.Logf("whole tree gone %s after Terminate (CTRL_BREAK)", d)
}

func TestTerminateThenKillAfterGrace(t *testing.T) {
	// The supervisor's sequence: Terminate, wait the grace period, Kill. Here the tree ignores CTRL_BREAK.
	const grace = 500 * time.Millisecond
	c, dir := tree(t, true, fgHelper(t), nil)
	root := c.Process.Pid
	fg, bg := helperPid(t, dir, "fg"), helperPid(t, dir, "bg")
	start := time.Now()
	Terminate(root)
	time.Sleep(grace)
	if !Alive(fg) || !Alive(bg) {
		t.Fatal("CTRL_BREAK-ignoring helpers should outlive the grace period")
	}
	Kill(root)
	waitGone(t, root, []int{fg, bg}, 2*time.Second)
	waitExit(t, c, 3*time.Second)
	if d := time.Since(start); d > grace+2*time.Second {
		t.Fatalf("tree took %s to go", d)
	}
}

func TestGrandchildHoldingThePipe(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	c, dir := tree(t, true, "echo root-done", pw)
	pw.Close()
	root := c.Process.Pid
	gc := helperPid(t, dir, "bg")
	waitExit(t, c, 5*time.Second) // the root exits at once ...
	if !GroupAlive(root) || !Alive(gc) {
		t.Fatal("the grandchild should still be running")
	}
	readDone := make(chan string, 1)
	go func() { b, _ := io.ReadAll(pr); readDone <- string(b) }()
	select {
	case <-readDone:
		t.Fatal("the pipe closed while the grandchild still holds it")
	case <-time.After(300 * time.Millisecond): // ... but the grandchild keeps the pipe open
	}
	Kill(root) // what the supervisor does after its drain timeout
	select {
	case out := <-readDone:
		if !strings.Contains(out, "root-done") {
			t.Fatalf("output %q", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the pipe is still open after Kill")
	}
	waitGone(t, root, []int{gc}, 2*time.Second)
}

func TestDetachedProcessIsNotInOurJobs(t *testing.T) {
	dir := t.TempDir()
	c := exec.Command(mustExe(t), "role=detached")
	c.Env = append(os.Environ(), "DALEQ_PROC_HELPER="+dir)
	Detach(c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	pid := helperPid(t, dir, "detached")
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	t.Logf("detached process in some job: %v (test process in a job: %v)", inJob(h), inJob(windows.CurrentProcess()))
	jobsMu.Lock()
	defer jobsMu.Unlock()
	for _, j := range jobs {
		if !j.closed && inThisJob(h, j.h) {
			t.Fatal("a detached process is in one of our kill-on-close jobs")
		}
	}
}

// TestWithoutConsole reruns the graceful test in a child that has no console, like the detached supervisor:
// there Terminate must borrow the command's console to deliver CTRL_BREAK.
func TestWithoutConsole(t *testing.T) {
	if os.Getenv("DALEQ_PROC_NOCONSOLE") == "1" {
		if hasConsole() {
			t.Fatal("expected no console")
		}
		return
	}
	out := filepath.Join(t.TempDir(), "out.txt")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(mustExe(t), "-test.run", "^(TestWithoutConsole|TestTerminateIsGraceful|TestTerminateThenKillAfterGrace|TestKillTakesTheWholeTree|TestGrandchildHoldingThePipe)$", "-test.v")
	c.Env = append(os.Environ(), "DALEQ_PROC_NOCONSOLE=1")
	c.Stdout, c.Stderr = f, f
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	err = c.Run()
	f.Close()
	b, _ := os.ReadFile(out)
	t.Logf("console-less run:\n%s", b)
	if err != nil {
		t.Fatalf("console-less run failed: %v", err)
	}
}

func mustExe(t *testing.T) string {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func inJob(h windows.Handle) bool { return inThisJob(h, 0) }

func inThisJob(h, job windows.Handle) bool {
	var in int32
	r, _, _ := procIsProcessInJob.Call(uintptr(h), uintptr(job), uintptr(unsafe.Pointer(&in)))
	return r != 0 && in != 0
}

func inOurJob(t *testing.T, root, pid int) bool {
	t.Helper()
	j, ok := jobOf(root)
	if !ok {
		t.Fatalf("no job for %d", root)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	return inThisJob(h, j.h)
}
