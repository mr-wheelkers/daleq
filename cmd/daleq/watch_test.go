package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/supervisor"
	"github.com/mr-wheelkers/daleq/internal/suptest"
	"github.com/mr-wheelkers/daleq/internal/watch"
)

// lines collects what a watcher prints.
type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buf.Len() == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(l.buf.String(), "\n"), "\n")
}

// about waits for a printed line about the job id that contains what, and returns it.
func (l *lines) about(t *testing.T, id, what string) string {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for _, line := range l.all() {
			if strings.HasPrefix(line, "daleq job "+id+" ") && strings.Contains(line, what) {
				return line
			}
		}
	}
	t.Fatalf("no line about %s with %q; printed:\n%s", id, what, strings.Join(l.all(), "\n"))
	return ""
}

func watchTestDaemon(t *testing.T, p store.Paths) (*server.Daemon, func()) {
	t.Helper()
	suptest.Attach(t)
	d, err := server.New(p, server.Config{PollMillis: 30}, func(paths store.Paths, id string) (int, error) {
		go func() { // supervisors as goroutines: they outlive the daemon, as real ones do
			_ = suptest.Run(paths, id, supervisor.Options{Tick: 20 * time.Millisecond, KillGrace: 300 * time.Millisecond,
				StatusEvery: 50 * time.Millisecond, DrainTimeout: time.Second})
		}()
		return os.Getpid(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d.SignalSupervisor = func(int) {}
	d.AdoptLock(func() {}) // two daemons in turn in this one process: the file lock would refuse the second
	l, err := d.Serve(p.Socket())
	if err != nil {
		t.Fatal(err)
	}
	d.Start()
	return d, func() { l.Close(); d.Stop() }
}

// The watcher against a real daemon on its socket: a job nobody waits for is reported when it ends, a job a wait
// call returned is not, ready_on is, another session's job is not, and a daemon restart loses and repeats nothing.
func TestWatchReportsJobEventsAcrossADaemonRestart(t *testing.T) {
	root, err := os.MkdirTemp("", "dw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	t.Setenv("DALEQ_LEASE", "")
	p := store.Paths{Root: root}
	cl := client.Client{Paths: p}
	submit := func(r model.Request) string {
		t.Helper()
		r.Cwd, r.Key, r.Kind = root, "-", model.IO
		res, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &r})
		if err != nil {
			t.Fatal(err)
		}
		return res.Job.ID
	}

	d, stopDaemon := watchTestDaemon(t, p)
	old := submit(model.Request{Cmd: "exit 9", Label: "before the watcher", Session: "s1"})
	if _, err := d.Wait(old, 10*time.Second, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	var out lines
	w := &watch.Watcher{Scope: watch.ScopeFor("s1", ""), Source: watchSource{cl}, Out: &out, Started: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- w.Run(ctx, 40*time.Millisecond) }()

	failed := submit(model.Request{Cmd: "sleep 0.3; echo boom; exit 3", Label: "unit tests", Session: "s1"})
	theirs := submit(model.Request{Cmd: "exit 4", Label: "someone else's", Session: "s2"})
	waited := submit(model.Request{Cmd: "sleep 0.3", Label: "waited for", Session: "s1"})
	if v, err := cl.WaitFor(waited, 10*time.Second, false, nil); err != nil || v.State != model.Succeeded {
		t.Fatalf("%v %s", err, v.State)
	}
	if res, err := cl.Call(server.Request{Op: server.OpStatus, Ref: waited}); err != nil || res.Job.Handed != model.Succeeded {
		t.Fatalf("a result a wait returned is not marked handed: %v %+v", err, res.Job)
	}
	if got := out.about(t, failed, ""); !strings.HasPrefix(got, "daleq job "+failed+" (unit tests) failed (exit 3, ") ||
		!strings.HasSuffix(got, "s). Check daleq_status "+failed+".") {
		t.Fatal(got)
	}

	srv := submit(model.Request{Cmd: "echo listening on 8080; sleep 30", Label: "dev server", Session: "s1", ReadyOn: "listening on"})
	out.about(t, srv, "(dev server) ready: ready_on matched, still running.")

	// The daemon goes away and another one takes over the same home, as after an update. The job that ends
	// meanwhile is reported once the new one answers.
	across := submit(model.Request{Cmd: "sleep 0.6; echo done", Label: "across the restart", Session: "s1"})
	stopDaemon()
	os.Remove(p.Socket())
	time.Sleep(900 * time.Millisecond)
	if _, err := cl.Call(server.Request{Op: server.OpPing}); err == nil {
		t.Fatal("the daemon still answers")
	}
	d, stopDaemon = watchTestDaemon(t, p)
	defer stopDaemon()
	out.about(t, across, "(across the restart) succeeded (exit 0")
	if _, err := d.Cancel(srv); err != nil {
		t.Fatal(err)
	}
	out.about(t, srv, "(dev server) cancelled")

	time.Sleep(300 * time.Millisecond) // a few more polls: nothing late, nothing twice
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	got := out.all()
	if len(got) != 4 {
		t.Fatalf("%d lines, want 4 (failed, ready, across, cancelled):\n%s", len(got), strings.Join(got, "\n"))
	}
	for _, line := range got {
		for _, id := range []string{old, theirs, waited} {
			if strings.Contains(line, id) {
				t.Errorf("reported a job that is old, another session's or waited for: %s", line)
			}
		}
	}
}

// DALEQ_WATCH=off keeps the command running, so the monitor does not end, but it asks the daemon nothing and
// prints nothing.
func TestWatchOffStaysQuietUntilStopped(t *testing.T) {
	root, err := os.MkdirTemp("", "dw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	t.Setenv("DALEQ_SOCKET", filepath.Join(root, "s.sock"))
	t.Setenv("DALEQ_WATCH", "off")
	p := store.Paths{Root: root}
	_, stopDaemon := watchTestDaemon(t, p)
	defer stopDaemon()
	cl := client.Client{Paths: p}
	if _, err := cl.Call(server.Request{Op: server.OpSubmit, Job: &model.Request{Cmd: "exit 1", Cwd: root, Key: "-"}}); err != nil {
		t.Fatal(err)
	}
	var out, errb lines
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		code int
		err  error
	}
	ran := make(chan result, 1)
	go func() {
		code, err := watchUntil(ctx, cl, []string{"--scope", "all", "--waited", "--every", "0.2", "-v"}, &out, &errb)
		ran <- result{code, err}
	}()
	select {
	case r := <-ran:
		t.Fatalf("ended on its own: %d %v", r.code, r.err)
	case <-time.After(800 * time.Millisecond):
	}
	cancel()
	if r := <-ran; r.code != 0 || r.err != nil {
		t.Fatalf("%d %v", r.code, r.err)
	}
	if got := out.all(); got != nil {
		t.Fatalf("printed %q", got)
	}
	if got := strings.Join(errb.all(), "\n"); !strings.Contains(got, "DALEQ_WATCH=off") {
		t.Fatalf("-v does not say it is off: %q", got)
	}
}

func TestWatchScopeFromFlagsAndEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CODE_SESSION_ID", "env-session")
	for _, c := range []struct {
		mode, session string
		want          string
	}{
		{"auto", "", "jobs of session env-session and jobs submitted "},
		{"auto", "given", "jobs of session given and jobs submitted "},
		{"session", "", "jobs of session env-session"},
		{"dir", "", "jobs submitted "},
		{"all", "", "every job"},
	} {
		s, err := watchScope(c.mode, c.session, dir)
		if err != nil || !strings.HasPrefix(s.Describe(), c.want) || (c.mode == "session" && s.Describe() != c.want) {
			t.Errorf("--scope %s --session %q: %v, %q", c.mode, c.session, err, s.Describe())
		}
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CLAUDE_SESSION_ID", "")
	if s, err := watchScope("auto", "", dir); err != nil || !strings.HasPrefix(s.Describe(), "jobs submitted ") {
		t.Errorf("auto without a session id: %v %q", err, s.Describe())
	}
	if _, err := watchScope("session", "", dir); err == nil {
		t.Error("--scope session without a session id was accepted")
	}
	if _, err := watchScope("mine", "", dir); err == nil {
		t.Error("an unknown scope was accepted")
	}
}
