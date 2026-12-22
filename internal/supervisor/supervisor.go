// Package supervisor runs one job's command and owns it until it ends. It runs as its own process
// (`daleq supervise`), detached from the daemon, so a daemon crash or restart never kills a job or loses its
// outcome: everything the daemon needs is in the job directory (output.log, status.json).
package supervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/probe"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
	"github.com/mr-wheelkers/daleq/internal/voice"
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
	OkExit         []int             `json:"ok_exit,omitempty"` // exit codes besides 0 that mean success

	// Ready probes (see ready.go). ReadyHosts are the hosts besides this machine that the HTTP and TCP probes may
	// reach, from the daemon's config.
	ReadyHTTP  string   `json:"ready_http,omitempty"`
	ReadyTCP   string   `json:"ready_tcp,omitempty"`
	ReadyCmd   string   `json:"ready_cmd,omitempty"`
	ReadyHosts []string `json:"ready_hosts,omitempty"`

	// A plugin job runs Plugin's Run (or, with Heal set, its Heal on that slot) instead of Cmd.
	Plugin string          `json:"plugin,omitempty"`
	Args   json.RawMessage `json:"args,omitempty"`
	Slots  []plugin.Slot   `json:"slots,omitempty"`
	Heal   *plugin.Slot    `json:"heal,omitempty"`
	// PluginConfig is the plugin's section of the daemon's config.
	PluginConfig json.RawMessage `json:"plugin_config,omitempty"`
	// LogCapBytes caps output.log (0 = no cap); see store.LogWriter.
	LogCapBytes int64    `json:"log_cap_bytes,omitempty"`
	Shell       string   `json:"shell,omitempty"`   // "" (sh / cmd.exe), sh, bash, cmd, powershell, pwsh
	Outputs     []string `json:"outputs,omitempty"` // read by the node when the job succeeds (pipelines)
	// Kind is the job's kind, "io" for one that mostly waits. On macOS every other job is started with application
	// policy (proc.AppPolicy), unless its env sets DALEQ_APP_POLICY=0.
	Kind string `json:"kind,omitempty"`
	// CPUs is the job's share of the node's CPU budget (its weight), 0 when it has none (io jobs, older daemons).
	// The command is told it: see cpuShareEnv.
	CPUs int `json:"cpus,omitempty"`
}

// Options tune a run; tests shorten the intervals.
type Options struct {
	Tick         time.Duration // watchdog interval
	KillGrace    time.Duration // SIGTERM → SIGKILL
	StatusEvery  time.Duration // how often last_output_at is persisted
	DrainTimeout time.Duration // how long to wait for output after the command exits (grandchildren may hold it)
	Probe        probe.Options // how often ready probes are tried; zero = probe.DefaultOptions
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
	// CRLF output (cmd.exe, most Windows tools): without this, `ready$` never matched, and the \r in a kill reason
	// sent the cursor back over "fail_on matched: …" when it was printed.
	l = bytes.TrimSuffix(l, []byte("\r"))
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

// lineSplitter cuts a stream into lines for a watch's OnLine.
type lineSplitter struct{ partial []byte }

// feed returns the complete lines in chunk (and any huge unterminated line), keeping the rest for later.
func (l *lineSplitter) feed(chunk []byte) []string {
	var out []string
	l.partial = append(l.partial, chunk...)
	for {
		i := indexByte(l.partial, '\n')
		if i < 0 {
			if len(l.partial) > maxLine {
				out = append(out, string(l.partial))
				l.partial = l.partial[:0]
			}
			return out
		}
		out = append(out, strings.TrimSuffix(string(l.partial[:i]), "\r"))
		l.partial = l.partial[i+1:]
	}
}

func (l *lineSplitter) flush() []string {
	if len(l.partial) == 0 {
		return nil
	}
	out := []string{strings.TrimSuffix(string(l.partial), "\r")}
	l.partial = nil
	return out
}

// session is one supervisor's state: the job's log, its last output, its status record, cancellation.
type session struct {
	paths store.Paths
	id    string
	opt   Options
	log   *store.LogWriter
	sigs  chan os.Signal

	mu         sync.Mutex // guards the log, endsNL, lastOutput, progress
	endsNL     bool
	lastOutput time.Time
	progress   *model.Progress // a plugin's latest count; copied into st on each status write
	inExec     atomic.Bool     // a step runs: its watchdog loop persists status, Progress must not write it itself
	appPolicy  bool            // commands start with application policy (macOS; see proc.AppPolicy)

	st         model.Status // written by the supervisor's main goroutine only
	lastStatus time.Time
	cancelled  bool
}

func (s *session) note(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := ""
	if !s.endsNL {
		prefix = "\n"
	}
	fmt.Fprintf(s.log, "%s[daleq %s] %s\n", prefix, time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, args...))
	s.endsNL = true
}

func (s *session) touch() {
	s.mu.Lock()
	s.lastOutput = time.Now()
	s.mu.Unlock()
}

func (s *session) writeStatus() {
	s.mu.Lock()
	s.st.LastOutputAt = ptrTime(s.lastOutput.UTC())
	if s.progress != nil {
		p := *s.progress
		s.st.Progress = &p
	} else {
		s.st.Progress = nil
	}
	s.mu.Unlock()
	_ = store.WriteJSON(s.paths.Status(s.id), s.st)
	s.lastStatus = time.Now()
}

// checkCancel notices a cancel file or a signal; once cancelled, always cancelled.
func (s *session) checkCancel() bool {
	if s.cancelled {
		return true
	}
	select {
	case <-s.sigs:
		s.cancelled = true
	default:
		if _, err := os.Stat(s.paths.Cancel(s.id)); err == nil {
			s.cancelled = true
		}
	}
	return s.cancelled
}

// watch is what a step is watched for.
type watch struct {
	Timeout time.Duration // 0 = none
	Idle    time.Duration // 0 = off; off once ready
	FailOn  *regexp.Regexp
	ReadyOn *regexp.Regexp
	Capture bool
	Quiet   bool              // output is not written to the job's log
	OnLine  func(line string) // sees each output line as it arrives (plugins counting progress)
	Cmd     string            // the shell command, for the hint when an idle kill follows silence
	Probes  []probe.Check     // ready probes polled while the command runs; the first to pass marks it ready
}

// stepResult is how a step ended.
type stepResult struct {
	Code     int
	Outcome  model.State // set when the supervisor stopped it: cancelled, timed_out, idle_killed, failed (fail_on)
	Reason   string
	FailHit  string // fail_on matched (possibly in the last output, after which the command exited by itself)
	Output   []byte
	Duration time.Duration
	StartErr error
}

const maxCapture = 8 << 20

// exec runs one command under the watchdogs, its output appended to the job's log. The command gets its own
// process group, stdin from /dev/null, and is killed with everything it started when the step ends.
func (s *session) exec(cmd *exec.Cmd, w watch) stepResult {
	began := time.Now()
	m := &matcher{failOn: w.FailOn, readyOn: w.ReadyOn}
	if s.appPolicy {
		cmd = proc.AppPolicy(cmd)
	}
	proc.NewGroup(cmd)
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return stepResult{Code: 127, StartErr: err}
	}
	defer devnull.Close()
	cmd.Stdin = devnull
	pr, pw, err := os.Pipe()
	if err != nil {
		return stepResult{Code: 127, StartErr: err}
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		pr.Close()
		s.note("could not start: %v", err)
		return stepResult{Code: 127, StartErr: err}
	}
	pw.Close()
	if err := proc.Started(cmd); err != nil {
		_ = cmd.Wait()
		pr.Close()
		s.note("could not start: %v", err)
		return stepResult{Code: 127, StartErr: err}
	}
	pid := cmd.Process.Pid
	s.st.ChildPID, s.st.ChildStartedAt = pid, ptrTime(time.Now().UTC())
	s.touch()
	s.writeStatus()
	s.inExec.Store(true)
	defer s.inExec.Store(false)

	var captured []byte
	var lines lineSplitter
	wrote := false // guarded by s.mu
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 32*1024)
		for {
			n, err := pr.Read(buf)
			if n > 0 && w.OnLine != nil { // outside s.mu: the callback may report progress
				for _, l := range lines.feed(buf[:n]) {
					w.OnLine(l)
				}
			}
			if n > 0 {
				s.mu.Lock()
				if !w.Quiet {
					_, _ = s.log.Write(buf[:n])
					s.endsNL = buf[n-1] == '\n'
				}
				s.lastOutput = time.Now()
				wrote = true
				m.feed(buf[:n])
				if w.Capture && len(captured) < maxCapture {
					captured = append(captured, buf[:n]...)
				}
				s.mu.Unlock()
			}
			if err != nil {
				if w.OnLine != nil {
					for _, l := range lines.flush() {
						w.OnLine(l)
					}
				}
				s.mu.Lock()
				m.flush()
				s.mu.Unlock()
				return
			}
		}
	}()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	probes := startProbes(w.Probes, s.opt.Probe)

	deadline := began.Add(w.Timeout)
	ticker := time.NewTicker(s.opt.Tick)
	defer ticker.Stop()
	var (
		res        stepResult
		killAt     time.Time
		lastMemory time.Time
		waitErr    error
		ready      bool
	)
	stop := func(state model.State, why string) {
		if res.Outcome != "" {
			return
		}
		res.Outcome, res.Reason = state, why
		probes.halt() // the job is ending: it cannot become ready any more
		s.note(voice.Say("%s; stopping process group %d", "%s. PROCESS GROUP %d WILL BE TERMINATED."), why, pid)
		proc.Terminate(pid)
		killAt = time.Now().Add(s.opt.KillGrace)
	}
	markReady := func(now time.Time, by string) {
		ready = true
		probes.halt() // ready is ready: whichever check came first, the others stop
		if s.st.ReadyAt == nil {
			s.st.ReadyAt, s.st.ReadyBy, s.st.State = ptrTime(now.UTC()), by, model.Ready
			s.writeStatus()
		}
	}
loop:
	for {
		select {
		case waitErr = <-exited:
			break loop
		case by := <-probes.ready:
			if !ready && res.Outcome == "" {
				s.note("ready: %s (%s)", model.ReadyNote(by), probes.target(by))
				markReady(time.Now(), by)
			}
		case now := <-ticker.C:
			s.mu.Lock()
			lo, failHit, readyHit, anything := s.lastOutput, m.failHit, m.readyHit, wrote
			s.mu.Unlock()
			if s.checkCancel() {
				stop(model.Cancelled, "cancelled")
			}
			if failHit != "" {
				stop(model.Failed, "fail_on matched: "+failHit)
			}
			if w.Timeout > 0 && now.After(deadline) {
				stop(model.TimedOut, fmt.Sprintf("timed out after %s", w.Timeout))
			}
			if readyHit && !ready {
				markReady(now, model.ByReadyOn)
			}
			if w.Idle > 0 && !ready && now.Sub(lo) >= w.Idle { // a ready server may go quiet
				why := fmt.Sprintf("no output for %s", w.Idle)
				if !anything && RedirectsOutput(w.Cmd) {
					why += "; the command sends its output to a file (>), so daleq saw none: let it write to " +
						"stdout (daleq keeps the log; read it with daleq logs), or raise idle_timeout_sec"
				}
				stop(model.IdleKilled, why)
			}
			if !killAt.IsZero() && now.After(killAt) {
				proc.Kill(pid)
				killAt = time.Time{}
			}
			if now.Sub(lastMemory) >= time.Second {
				lastMemory = now
				if mb := proc.TreeMemoryMB(pid); mb > s.st.PeakMemoryMB {
					s.st.PeakMemoryMB = mb
				}
			}
			if now.Sub(s.lastStatus) >= s.opt.StatusEvery {
				s.writeStatus()
			}
		}
	}
	// No probe outlives the command: this returns once the attempt under way, if any, has been stopped.
	lastProbe := probes.wait()
	// The command is gone; whatever it started may still hold the pipe.
	select {
	case <-readDone:
	case <-time.After(s.opt.DrainTimeout):
		proc.Kill(pid)
		select {
		case <-readDone:
		case <-time.After(2 * time.Second):
			pr.Close() // unblocks the reader, so no OnLine call outlives the step
			<-readDone
		}
	}
	if proc.GroupAlive(pid) { // leftovers of a finished command are not allowed to linger
		proc.Kill(pid)
	}
	for _, c := range w.Probes {
		if why := lastProbe[c.Name]; why != "" && !ready {
			s.note("%s (%s) was never ready: %s", c.Name, c.Target, why)
		}
	}
	s.mu.Lock()
	res.FailHit = m.failHit
	res.Output = captured
	s.mu.Unlock()
	res.Code = exitCode(waitErr)
	res.Duration = time.Since(began)
	return res
}

// Run executes the job in paths.JobDir(id) and returns when it has ended and status.json holds the outcome.
func Run(paths store.Paths, id string, opt Options) error {
	// Before anything else: a cancel arriving this early must not kill us with the default action and leave the
	// command unsupervised.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(sigs)
	// The lock is how the daemon knows we are alive, immune to pid reuse. A node checking whether we are alive
	// takes the lock for an instant (proc.LockHeld), so a busy lock is retried briefly; a lock that stays busy
	// means another supervisor runs this job.
	release, err := proc.HoldLock(paths.SupervisorLock(id))
	for deadline := time.Now().Add(250 * time.Millisecond); errors.Is(err, proc.ErrLocked) && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
		release, err = proc.HoldLock(paths.SupervisorLock(id))
	}
	if err != nil {
		return fmt.Errorf("supervisor lock: %w", err)
	}
	// A node removes status.json before it launches us; finding one means this job was supervised already (a
	// second supervisor that got the lock after the first finished must not run the command again).
	if _, err := os.Stat(paths.Status(id)); err == nil {
		release()
		return fmt.Errorf("job %s already has a supervisor's status; refusing to run it again", id)
	}
	defer release()

	s := &session{paths: paths, id: id, opt: opt, sigs: sigs, endsNL: true, lastOutput: time.Now(),
		st: model.Status{SupervisorPID: os.Getpid(), StartedAt: time.Now().UTC(), State: model.Running}}
	fail := func(err error) error {
		now := time.Now().UTC()
		code := 127
		s.st.State, s.st.Error, s.st.FinishedAt, s.st.ExitCode = model.Failed, err.Error(), &now, &code
		_ = store.WriteJSON(paths.Status(id), s.st)
		return err
	}
	var spec Spec
	if err := store.ReadJSON(paths.Spec(id), &spec); err != nil {
		return fail(fmt.Errorf("read spec: %w", err))
	}
	s.appPolicy = spec.Kind != string(model.IO) && spec.Env["DALEQ_APP_POLICY"] != "0"
	var w watch
	if spec.FailOn != "" {
		if w.FailOn, err = regexp.Compile(spec.FailOn); err != nil {
			return fail(fmt.Errorf("fail_on: %w", err))
		}
	}
	if spec.ReadyOn != "" {
		if w.ReadyOn, err = regexp.Compile(spec.ReadyOn); err != nil {
			return fail(fmt.Errorf("ready_on: %w", err))
		}
	}
	w.Timeout = time.Duration(spec.TimeoutSec) * time.Second
	w.Idle = time.Duration(spec.IdleTimeoutSec) * time.Second
	w.Cmd = spec.Cmd
	if spec.Plugin == "" {
		if w.Probes, err = readyProbes(spec); err != nil {
			return fail(err)
		}
	}
	if s.log, err = store.OpenLog(paths, id, spec.LogCapBytes); err != nil {
		return fail(fmt.Errorf("open log: %w", err))
	}
	defer s.log.Close()
	if fi, err := os.Stat(spec.Cwd); err != nil || !fi.IsDir() {
		s.note("working directory %s is gone", spec.Cwd)
		return fail(fmt.Errorf("cwd: %s is not a directory", spec.Cwd))
	}

	if spec.Plugin != "" {
		return s.runPlugin(spec, w, fail)
	}

	// Pipelines fail when any command in them fails (pipefail), unless the job's env sets DALEQ_PIPEFAIL=0.
	cmd, err := proc.ShellNamed(spec.Shell, spec.Cmd, spec.Env["DALEQ_PIPEFAIL"] != "0")
	if err != nil {
		return fail(err)
	}
	cmd.Dir = spec.Cwd
	cmd.Env = cpuShareEnv(buildEnv(spec.Path, spec.Env), spec.CPUs)
	r := s.exec(cmd, w)
	if r.StartErr != nil {
		return fail(fmt.Errorf("start: %w", r.StartErr))
	}
	now := time.Now().UTC()
	s.st.ExitCode, s.st.FinishedAt = &r.Code, &now
	switch {
	case r.Outcome != "":
		s.st.State, s.st.KillReason = r.Outcome, r.Reason
	case r.FailHit != "": // matched in the last output before exit
		s.st.State, s.st.KillReason = model.Failed, "fail_on matched: "+r.FailHit
	case r.Code == 0:
		s.st.State = model.Succeeded
	case slices.Contains(spec.OkExit, r.Code):
		s.st.State, s.st.KillReason = model.Succeeded, fmt.Sprintf("exit %d is ok (ok_exit)", r.Code)
	default:
		s.st.State = model.Failed
	}
	s.writeStatus()
	return nil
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

// cpuShareEnv tells a job how much of the machine it was given. The scheduler counts a job's weight against the
// node's CPU budget, but a build tool that is not told starts one compiler per core in every job: three jobs of
// weight 8 on 24 cores then run 72 compilers and linkers, and their memory adds up the same way.
//
// DALEQ_CPUS is always set (1 for a job that named no weight). The variables build tools read themselves are set
// only for a share of 2 or more, because 1 is also what a job gets that never said how much it uses, and one
// compiler at a time would cripple it. A variable the job or the machine already sets is left alone.
func cpuShareEnv(env []string, cpus int) []string {
	if cpus <= 0 {
		return env
	}
	has := map[string]bool{}
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i > 0 {
			k := kv[:i]
			if runtime.GOOS == "windows" {
				k = strings.ToUpper(k)
			}
			has[k] = true
		}
	}
	n := strconv.Itoa(cpus)
	add := func(k, v string) {
		if !has[k] {
			env = append(env, k+"="+v)
		}
	}
	add("DALEQ_CPUS", n)
	if cpus >= 2 {
		add("CARGO_BUILD_JOBS", n)
		add("CMAKE_BUILD_PARALLEL_LEVEL", n)
		add("MAKEFLAGS", "-j"+n)
	}
	return env
}

// redirectNoise is redirection that leaves output on the job's stdout or throws away what nobody wanted.
var redirectNoise = regexp.MustCompile(`[0-9]?>&[0-9]|[0-9]?>>?\s*(/dev/null|nul|NUL|\$null)\b`)

// RedirectsOutput reports whether cmd sends output to a file (`> out.log`, `>> x`, `&> f`), which leaves the job's
// own output empty. It is a guess for a hint, quoting included: the redirect is often inside sh -c '…'.
func RedirectsOutput(cmd string) bool {
	return strings.Contains(redirectNoise.ReplaceAllString(cmd, ""), ">")
}
