package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
	"github.com/mr-wheelkers/daleq/internal/suptest"
)

// cliDaemon serves a daemon with a shell pool "phones" (slots p-a, p-b) for run() to talk to.
func cliDaemon(t *testing.T) {
	t.Helper()
	suptest.Attach(t)
	root, err := os.MkdirTemp("", "tc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	t.Setenv("DALEQ_HOME", root)
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	t.Setenv("DALEQ_LEASE", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-cli")
	pools, _ := json.Marshal(map[string]any{"phones": map[string]any{"slots": []string{"p-a", "p-b"}, "heal": "true"}})
	p := store.Paths{Root: root}
	d, err := server.New(p, server.Config{PollMillis: 30, Plugins: map[string]json.RawMessage{"shell": pools}},
		func(p store.Paths, id string) (int, error) {
			go suptest.Run(p, id, supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 200 * time.Millisecond, StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second})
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
}

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestLeaseCLI(t *testing.T) {
	cliDaemon(t)
	code, out, errOut := runCLI(t, "lease", "phones", "--note", "screenshots")
	if code != 0 || !strings.Contains(out, "DALEQ_SLOT_PHONES=p-a\n") || !strings.Contains(out, "daleq release lease-") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	first := strings.TrimSuffix(strings.Fields(out)[1], ":")

	code, out, _ = runCLI(t, "lease", "phones", "--json", "--ttl", "30")
	var second server.Lease
	if code != 0 || json.Unmarshal([]byte(out), &second) != nil || second.SlotID != "p-b" || second.TTLSec != 30 || second.Holder != "sess-cli" {
		t.Fatalf("%d %q", code, out)
	}
	if code, _, errOut = runCLI(t, "lease", "phones"); code != 75 || !strings.Contains(errOut, "no free slot") {
		t.Fatalf("all leased: %d %q", code, errOut)
	}

	// DALEQ_LEASE makes any call renew; lease renew does it explicitly.
	t.Setenv("DALEQ_LEASE", first)
	runCLI(t, "list")
	t.Setenv("DALEQ_LEASE", "")
	if code, out, _ = runCLI(t, "lease", "renew", first); code != 0 || !strings.Contains(out, "renewed") {
		t.Fatalf("%d %q", code, out)
	}
	code, out, _ = runCLI(t, "leases", "--json")
	var ls []server.Lease
	if code != 0 || json.Unmarshal([]byte(out), &ls) != nil {
		t.Fatalf("%d %q", code, out)
	}
	for _, l := range ls {
		if l.ID == first && l.Renewals != 2 {
			t.Fatalf("renewals %d, want 2", l.Renewals)
		}
	}
	if code, out, _ = runCLI(t, "pools"); code != 0 || !strings.Contains(out, "busy      "+first) || !strings.Contains(out, "holder sess-cli  screenshots") {
		t.Fatalf("%d %q", code, out)
	}

	if code, out, _ = runCLI(t, "release", first); code != 0 || !strings.Contains(out, "released") {
		t.Fatalf("%d %q", code, out)
	}
	if code, _, errOut = runCLI(t, "lease", "renew", first); code != 1 || !strings.Contains(errOut, "ended (released)") {
		t.Fatalf("renew a released lease: %d %q", code, errOut)
	}
	// The released slot heals, then serves the next lease.
	if code, out, errOut = runCLI(t, "lease", "phones", "--wait", "10"); code != 0 || !strings.Contains(out, "=p-a") {
		t.Fatalf("%d %q %q", code, out, errOut)
	}
	if code, out, _ = runCLI(t, "pools"); !strings.Contains(out, "on phones/1: held") || !strings.Contains(out, "released") {
		t.Fatalf("recent leases in pools: %q", out)
	}
	if code, out, _ = runCLI(t, "top", "--once"); code != 0 || !strings.Contains(out, "2 leased") || !strings.Contains(out, "sess-cli") {
		t.Fatalf("%d %q", code, out)
	}
	if code, out, _ = runCLI(t, "doctor"); !strings.Contains(out, "lease lease-") {
		t.Fatalf("doctor: %q", out)
	}
	if code, _, _ = runCLI(t, "lease"); code != 64 {
		t.Fatalf("usage: %d", code)
	}
}

func TestSubmitPassesDashArgumentsAndQuiet(t *testing.T) {
	cliDaemon(t)
	dir := t.TempDir()
	args := []string{"submit", "--cwd", dir, "--key", "-", "--wait", "-q"}
	if runtime.GOOS == "windows" {
		// The arguments are a program's, quoted for the job's shell: cmd.exe has no printf and cannot be given a %.
		args = append(args, "--shell", "sh")
	}
	code, out, errOut := runCLI(t, append(args, "--", "printf", "[%s]", "-n", "a b", "-warnaserror")...)
	if code != 0 || !strings.HasSuffix(out, "\n[-n][a b][-warnaserror]\n") || strings.Count(out, "\n") != 2 || errOut != "" {
		t.Fatalf("code %d, out %q, stderr %q", code, out, errOut)
	}
	if !strings.Contains(strings.SplitN(out, "\n", 2)[0], "succeeded") {
		t.Fatalf("first line is the state: %q", out)
	}
	if code, _, errOut := runCLI(t, "submit", "--cwd", dir, "printf", "-n", "x"); code != 64 || !strings.Contains(errOut, "after --") {
		t.Fatalf("an unknown flag without -- points at --: %d %q", code, errOut)
	}
}

func TestCancelReturnsOnceStopped(t *testing.T) {
	cliDaemon(t)
	_, out, _ := runCLI(t, "submit", "--cwd", t.TempDir(), "--key", "-", "--kind", "io", "--", "echo up; sleep 30")
	id := strings.TrimSpace(out)
	for i := 0; i < 100; i++ { // until it runs
		if _, s, _ := runCLI(t, "status", id); strings.Contains(s, "running") {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	code, out, _ := runCLI(t, "cancel", id)
	if code != 0 || !strings.Contains(out, "cancelled") {
		t.Fatalf("cancel should report the final state: %d %q", code, out)
	}
}

func TestReusedResultIsLoudAndLabelsFilter(t *testing.T) {
	cliDaemon(t)
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git unavailable: %v %s", err, out)
		}
	}
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("in.json\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "in.json"), []byte("7"), 0o644)
	submit := func() string {
		_, out, _ := runCLI(t, "submit", "--cwd", dir, "--label", "p4-live final", "--wait", "-q", "--", "cat in.json")
		return out
	}
	if out := submit(); strings.Contains(out, "REUSED") || !strings.HasSuffix(out, "\n7\n") {
		t.Fatalf("first run: %q", out)
	}
	if out := submit(); !strings.Contains(out, "REUSED") || !strings.Contains(out, "--force") {
		t.Fatalf("a reused result says so on stdout, even with -q: %q", out)
	}
	os.WriteFile(filepath.Join(dir, "in.json"), []byte("9"), 0o644) // gitignored, but named by the command
	if out := submit(); strings.Contains(out, "REUSED") || !strings.HasSuffix(out, "\n9\n") {
		t.Fatalf("an edited input the command names must run again: %q", out)
	}
	runCLI(t, "submit", "--cwd", dir, "--key", "-", "--label", "other", "--wait", "-q", "--", "true")
	_, out, _ := runCLI(t, "list", "--label", "LIVE FINAL")
	if strings.Count(out, "\n") != 2 || !strings.Contains(out, "[p4-live final] cat in.json") || strings.Contains(out, "other") {
		t.Fatalf("list --label: %q", out)
	}
}

func TestOkExitCountsAsSuccess(t *testing.T) {
	cliDaemon(t)
	dir := t.TempDir()
	code, out, _ := runCLI(t, "submit", "--cwd", dir, "--key", "-", "--ok-exit", "77", "--wait", "-q", "--", "echo skipped; exit 77")
	if code != 0 || !strings.Contains(out, "succeeded (exit 77)") {
		t.Fatalf("ok exit: %d %q", code, out)
	}
	if code, out, _ := runCLI(t, "submit", "--cwd", dir, "--key", "-", "--ok-exit", "77", "--wait", "-q", "--", "exit 3"); code != 1 || !strings.Contains(out, "failed") {
		t.Fatalf("other codes still fail: %d %q", code, out)
	}
	if code, _, _ := runCLI(t, "submit", "--ok-exit", "abc", "--", "true"); code != 64 {
		t.Fatalf("bad --ok-exit: %d", code)
	}
}

func TestQuieterShowsTheTailOnlyOnFailure(t *testing.T) {
	cliDaemon(t)
	dir := t.TempDir()
	run := func(cmd string) (int, string) {
		code, out, _ := runCLI(t, "submit", "--cwd", dir, "--key", "-", "--wait", "-qq", "--", cmd)
		return code, out
	}
	if code, out := run("echo building; echo done"); code != 0 || strings.Count(out, "\n") != 1 || !strings.Contains(out, "succeeded") {
		t.Fatalf("success: one line: %d %q", code, out)
	}
	if code, out := run("echo '--- FAIL: TestX'; true"); code != 0 || !strings.Contains(out, "warning:") || !strings.Contains(out, "--- FAIL") {
		t.Fatalf("a success that reads like a failure warns: %d %q", code, out)
	}
	if code, out := run("echo broke; exit 2"); code != 1 || !strings.HasSuffix(out, "\nbroke\n") {
		t.Fatalf("failure keeps the tail: %d %q", code, out)
	}
}

func TestQuieterPrintsTheTestSummary(t *testing.T) {
	cliDaemon(t)
	dir := t.TempDir()
	run := func(args ...string) (int, string) {
		code, out, _ := runCLI(t, append([]string{"submit", "--cwd", dir, "--key", "-", "--wait", "-qq"}, args...)...)
		return code, out
	}
	// MTP prints its summary over several lines, with CRLF on Windows; the whole run comes back.
	mtp := `printf 'building\r\nTest run summary: Passed!\r\n  total: 12\r\n  failed: 0\r\n  succeeded: 12\r\n  skipped: 0\r\n  duration: 1s\r\n'`
	code, out := run("--", mtp)
	if code != 0 || !strings.Contains(out, "succeeded") || !strings.Contains(out, "\nTest run summary: Passed!\n  total: 12\n  failed: 0\n  succeeded: 12\n  skipped: 0\n") || strings.Contains(out, "building") {
		t.Fatalf("mtp summary: %d %q", code, out)
	}
	if _, out := run("--", "printf 'ok  \\tex/a\\t0.1s\\nnoise\\nok  \\tex/b\\t0.2s\\n'"); !strings.HasSuffix(out, "\nok  \tex/b\t0.2s\n") || strings.Contains(out, "ex/a") || strings.Contains(out, "noise") {
		t.Fatalf("the last run only: %q", out)
	}
	// go test ./...: one ok line per package, "?" lines between; the last package may have had nothing to run.
	gotest := "printf 'ok  \\tex/a\\t0.1s\\n?   \\tex/b\\t[no test files]\\nok  \\tex/c\\t0.1s\\nok  \\tex/d\\t0.1s [no tests to run]\\n'"
	if _, out := run("--", gotest); !strings.HasSuffix(out, "\ngo test: tests ran in 2 package(s), 1 had no tests to run\n") {
		t.Fatalf("go test summary: %q", out)
	}
	if _, out := run("--", "echo nothing to see"); strings.Count(out, "\n") != 1 {
		t.Fatalf("no summary, one line: %q", out)
	}
	if _, out := run("--summary", `^built \d+`, "--", "echo built 3 targets; echo ok  x y"); !strings.HasSuffix(out, "\nbuilt 3 targets\n") || strings.Contains(out, "ok  x") {
		t.Fatalf("--summary replaces the built-in patterns: %q", out)
	}
	if code, _, _ := runCLI(t, "submit", "--cwd", dir, "--wait", "-qq", "--summary", "(", "--", "true"); code != 64 {
		t.Fatalf("a bad --summary is a usage error: %d", code)
	}
}
