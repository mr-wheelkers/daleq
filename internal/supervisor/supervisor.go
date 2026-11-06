// Package supervisor runs one job's command and owns it until it ends. It runs as its own process
// (`taskd supervise`), detached from the daemon, so a daemon crash or restart never kills a job or loses its
// outcome: everything the daemon needs is in the job directory (output.log, status.json).
package supervisor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// Spec is the fully resolved command the daemon hands to a supervisor.
type Spec struct {
	Cmd            string            `json:"cmd"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSec     int               `json:"timeout_sec"`
	IdleTimeoutSec int               `json:"idle_timeout_sec"` // 0 = off; also off once ready
	Path           string            `json:"path,omitempty"`   // the submitting client's PATH
	FailOn         string            `json:"fail_on,omitempty"`
	ReadyOn        string            `json:"ready_on,omitempty"`
	LogCapBytes    int64             `json:"log_cap_bytes,omitempty"` // 0 = no cap; see store.LogWriter
}

// Options tune a run; tests shorten the intervals.
type Options struct {
	Tick         time.Duration // watchdog interval
	KillGrace    time.Duration // SIGTERM → SIGKILL
	StatusEvery  time.Duration // how often last_output_at is persisted
	DrainTimeout time.Duration // how long to wait for output after the command exits (grandchildren may hold it)
}

// DefaultOptions for real runs.
func DefaultOptions() Options {
	return Options{Tick: 200 * time.Millisecond, KillGrace: 5 * time.Second, StatusEvery: 2 * time.Second, DrainTimeout: 5 * time.Second}
}

// matcher watches output line by line for fail_on / ready_on.
type matcher struct {
	failOn, readyOn *regexp.Regexp
	partial         []byte
	failHit         string
	readyHit        bool
}

const maxLine = 64 * 1024

func (m *matcher) feed(chunk []byte) {
	if m.failOn == nil && m.readyOn == nil {
		return
	}
	m.partial = append(m.partial, chunk...)
	for {
		i := indexByte(m.partial, '\n')
		if i < 0 {
			if len(m.partial) > maxLine { // a huge unterminated line: check what we have and move on
				m.line(m.partial)
				m.partial = m.partial[:0]
			}
			return
		}
		m.line(m.partial[:i])
		m.partial = m.partial[i+1:]
	}
}

func (m *matcher) flush() {
	if len(m.partial) > 0 {
		m.line(m.partial)
		m.partial = nil
	}
}

func (m *matcher) line(l []byte) {
	if m.failOn != nil && m.failHit == "" && m.failOn.Match(l) {
		s := string(l)
		if len(s) > 200 {
			s = s[:200] + "…"
		}
		m.failHit = s
	}
	if m.readyOn != nil && !m.readyHit && m.readyOn.Match(l) {
		m.readyHit = true
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// Run executes the job in paths.JobDir(id) and returns when it has ended and status.json holds the outcome.
func Run(paths store.Paths, id string, opt Options) error {
	// Before anything else: a cancel arriving this early must not kill us with the default action and leave the
	// command unsupervised.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(sigs)
	// The lock is how the daemon knows we are alive, immune to pid reuse.
	release, err := proc.HoldLock(paths.SupervisorLock(id))
	if err != nil {
		return fmt.Errorf("supervisor lock: %w", err)
	}
	defer release()

	var spec Spec
	if err := store.ReadJSON(paths.Spec(id), &spec); err != nil {
		return fmt.Errorf("read spec: %w", err)
	}
	st := model.Status{SupervisorPID: os.Getpid(), StartedAt: time.Now().UTC(), State: model.Running}
	fail := func(err error) error {
		now := time.Now().UTC()
		code := 127
		st.State, st.Error, st.FinishedAt, st.ExitCode = model.Failed, err.Error(), &now, &code
		_ = store.WriteJSON(paths.Status(id), st)
		return err
	}

	m := &matcher{}
	if spec.FailOn != "" {
		if m.failOn, err = regexp.Compile(spec.FailOn); err != nil {
			return fail(fmt.Errorf("fail_on: %w", err))
		}
	}
	if spec.ReadyOn != "" {
		if m.readyOn, err = regexp.Compile(spec.ReadyOn); err != nil {
			return fail(fmt.Errorf("ready_on: %w", err))
		}
	}

	logf, err := store.OpenLog(paths, id, spec.LogCapBytes)
	if err != nil {
		return fail(fmt.Errorf("open log: %w", err))
	}
	defer logf.Close()
	var mu sync.Mutex
	endsWithNewline := true
	note := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		prefix := ""
		if !endsWithNewline {
			prefix = "\n"
		}
		fmt.Fprintf(logf, "%s[taskd %s] %s\n", prefix, time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
		endsWithNewline = true
	}

	cmd := proc.Shell(spec.Cmd)
	cmd.Dir = spec.Cwd
	cmd.Env = buildEnv(spec.Path, spec.Env)
	proc.NewGroup(cmd)
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return fail(err)
	}
	defer devnull.Close()
	cmd.Stdin = devnull
	pr, pw, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		note("could not start: %v", err)
		return fail(fmt.Errorf("start: %w", err))
	}
	pw.Close()
	pid := cmd.Process.Pid
	st.ChildPID = pid
	st.ChildStartedAt = ptrTime(time.Now().UTC())

	lastOutput := time.Now()
	st.LastOutputAt = ptrTime(lastOutput.UTC())
	_ = store.WriteJSON(paths.Status(id), st)

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 32*1024)
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				mu.Lock()
				_, _ = logf.Write(buf[:n])
				endsWithNewline = buf[n-1] == '\n'
				lastOutput = time.Now()
				m.feed(buf[:n])
				mu.Unlock()
			}
			if err != nil {
				mu.Lock()
				m.flush()
				mu.Unlock()
				return
			}
		}
	}()

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.Now().Add(time.Duration(spec.TimeoutSec) * time.Second)
	idle := time.Duration(spec.IdleTimeoutSec) * time.Second
	ticker := time.NewTicker(opt.Tick)
	defer ticker.Stop()

	var (
		outcome    model.State // set when taskd ends the command
		reason     string
		killAt     time.Time
		waitErr    error
		lastStatus = time.Now()
	)
	stop := func(s model.State, why string) {
		if outcome != "" {
			return
		}
		outcome, reason = s, why
		note("%s; stopping process group %d", why, pid)
		proc.Terminate(pid)
		killAt = time.Now().Add(opt.KillGrace)
	}

loop:
	for {
		select {
		case waitErr = <-exited:
			break loop
		case <-sigs:
			stop(model.Cancelled, "cancelled")
		case now := <-ticker.C:
			mu.Lock()
			lo, failHit, readyHit := lastOutput, m.failHit, m.readyHit
			mu.Unlock()
			if _, err := os.Stat(paths.Cancel(id)); err == nil {
				stop(model.Cancelled, "cancelled")
			}
			if failHit != "" {
				stop(model.Failed, "fail_on matched: "+failHit)
			}
			if spec.TimeoutSec > 0 && now.After(deadline) {
				stop(model.TimedOut, fmt.Sprintf("timed out after %s", time.Duration(spec.TimeoutSec)*time.Second))
			}
			if idle > 0 && st.ReadyAt == nil && !readyHit && now.Sub(lo) >= idle { // a ready server may go quiet
				stop(model.IdleKilled, fmt.Sprintf("no output for %s", idle))
			}
			changed := false
			if readyHit && st.ReadyAt == nil {
				st.ReadyAt, st.State = ptrTime(now.UTC()), model.Ready
				changed = true
			}
			if !killAt.IsZero() && now.After(killAt) {
				proc.Kill(pid)
				killAt = time.Time{}
			}
			if changed || now.Sub(lastStatus) >= opt.StatusEvery {
				st.LastOutputAt = ptrTime(lo.UTC())
				_ = store.WriteJSON(paths.Status(id), st)
				lastStatus = now
			}
		}
	}

	// The command is gone; whatever it started may still hold the pipe.
	select {
	case <-readDone:
	case <-time.After(opt.DrainTimeout):
		proc.Kill(pid)
		select {
		case <-readDone:
		case <-time.After(2 * time.Second):
			pr.Close()
		}
	}
	if proc.GroupAlive(pid) { // leftovers of a finished command are not allowed to linger
		proc.Kill(pid)
	}

	code := exitCode(waitErr)
	now := time.Now().UTC()
	mu.Lock()
	st.LastOutputAt = ptrTime(lastOutput.UTC())
	failHit := m.failHit
	mu.Unlock()
	st.ExitCode, st.FinishedAt = &code, &now
	switch {
	case outcome != "":
		st.State, st.KillReason = outcome, reason
	case failHit != "": // matched in the last output before exit
		st.State, st.KillReason = model.Failed, "fail_on matched: "+failHit
	case code == 0:
		st.State = model.Succeeded
	default:
		st.State = model.Failed
	}
	return store.WriteJSON(paths.Status(id), st)
}

func ptrTime(t time.Time) *time.Time { return &t }

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 127
}

// buildEnv is the daemon's environment, made non-interactive, plus the job's own variables.
func buildEnv(path string, extra map[string]string) []string {
	env := os.Environ()
	if path != "" {
		env = append(env, "PATH="+path)
	}
	for k, v := range map[string]string{
		"CI": "true", "TERM": "dumb", "NO_COLOR": "1", "GIT_TERMINAL_PROMPT": "0", "GIT_EDITOR": "true",
		"PAGER": "cat", "GIT_PAGER": "cat", "DEBIAN_FRONTEND": "noninteractive", "npm_config_yes": "true",
	} {
		env = append(env, k+"="+v)
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}
