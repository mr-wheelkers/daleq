package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/proc"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// pluginEnv is the plugin.Env a supervisor hands to a plugin: every step runs through session.exec.
type pluginEnv struct {
	s        *session
	spec     Spec
	deadline time.Time // the job's wall clock
	idle     time.Duration
}

func (e *pluginEnv) Exec(ctx context.Context, argv []string, opt plugin.ExecOptions) plugin.ExecResult {
	if len(argv) == 0 {
		return plugin.ExecResult{ExitCode: 127}
	}
	if e.s.checkCancel() || ctx.Err() != nil {
		return plugin.ExecResult{ExitCode: -1, Cancelled: true}
	}
	remaining := time.Until(e.deadline)
	if remaining <= 0 {
		return plugin.ExecResult{ExitCode: -1, TimedOut: true}
	}
	w := watch{Timeout: remaining, Idle: e.idle, Capture: opt.Capture, Quiet: opt.Quiet, OnLine: opt.OnLine}
	if opt.Timeout > 0 && opt.Timeout < remaining {
		w.Timeout = opt.Timeout
	}
	if opt.IdleTimeout > 0 {
		w.Idle = opt.IdleTimeout
	}
	if opt.FailOn != "" {
		re, err := regexp.Compile(opt.FailOn)
		if err != nil {
			e.s.note("bad fail_on %q: %v", opt.FailOn, err)
			return plugin.ExecResult{ExitCode: 127}
		}
		w.FailOn = re
	}
	cmd := exec.Command(argv[0], argv[1:]...) // hidden by NewGroup in session.exec, like job commands
	if opt.Shell {
		cmd = proc.Shell(argv[0])
	}
	cmd.Dir = e.spec.Cwd
	if opt.Dir != "" {
		cmd.Dir = opt.Dir
	}
	env := map[string]string{}
	for k, v := range e.spec.Env {
		env[k] = v
	}
	for k, v := range opt.Env {
		env[k] = v
	}
	cmd.Env = cpuShareEnv(buildEnv(e.spec.Path, env), e.spec.CPUs)
	e.s.note("$ %s", strings.Join(argv, " "))
	r := e.s.exec(cmd, w)
	out := plugin.ExecResult{ExitCode: r.Code, FailHit: r.FailHit, Duration: r.Duration, Output: string(r.Output)}
	switch r.Outcome {
	case model.TimedOut:
		out.TimedOut = true
	case model.IdleKilled:
		out.IdleKilled = true
	case model.Cancelled:
		out.Cancelled = true
	}
	if r.StartErr != nil {
		out.ExitCode = 127
	}
	return out
}

func (e *pluginEnv) Phase(name string) {
	e.s.touch() // a new phase is progress
	e.s.mu.Lock()
	e.s.progress = nil // counts belong to the phase they were made in
	e.s.mu.Unlock()
	e.s.st.Phase = name
	e.s.note("phase: %s", name)
	e.s.writeStatus()
}

func (e *pluginEnv) Progress(label string, done, total int) {
	var p *model.Progress
	if label != "" {
		p = &model.Progress{Label: label, Done: max(done, 0), Total: max(total, 0)}
	}
	e.s.mu.Lock()
	changed := (p == nil) != (e.s.progress == nil) || (p != nil && *p != *e.s.progress)
	e.s.progress = p
	if changed {
		e.s.lastOutput = time.Now() // counted work is activity for the idle watchdog
	}
	e.s.mu.Unlock()
	// While a step runs (and OnLine callbacks fire on its reader), its watchdog loop persists the status every
	// StatusEvery; otherwise we are on the plugin's own goroutine and write it now.
	if changed && !e.s.inExec.Load() {
		e.s.writeStatus()
	}
}

func (e *pluginEnv) Logf(format string, args ...any) { e.s.note(format, args...) }

func (e *pluginEnv) Cancelled() bool { return e.s.checkCancel() }

func (e *pluginEnv) Config() json.RawMessage { return e.spec.PluginConfig }

// stateOf maps a plugin status to a job state.
func stateOf(st plugin.Status) model.State {
	switch st {
	case plugin.Passed:
		return model.Succeeded
	case plugin.Timeout:
		return model.TimedOut
	case plugin.Cancelled:
		return model.Cancelled
	}
	return model.Failed
}

func (s *session) runPlugin(spec Spec, w watch, fail func(error) error) error {
	p, ok := plugin.Get(spec.Plugin)
	if !ok {
		s.note("unknown plugin %q (this daleq has: %s)", spec.Plugin, strings.Join(plugin.Names(), ", "))
		return fail(fmt.Errorf("unknown plugin %q", spec.Plugin))
	}
	env := &pluginEnv{s: s, spec: spec, deadline: time.Now().Add(w.Timeout), idle: w.Idle}
	if w.Timeout <= 0 {
		env.deadline = time.Now().Add(24 * time.Hour)
	}
	// The job's wall clock bounds everything the plugin does, not only its Exec steps (e.g. waiting on a lock).
	ctx, cancel := context.WithDeadline(context.Background(), env.deadline)
	defer cancel()

	result := func() (r plugin.Result) {
		defer func() {
			if v := recover(); v != nil {
				s.note("plugin %s panicked: %v", spec.Plugin, v)
				r = plugin.Result{Status: plugin.Infra, Summary: fmt.Sprintf("plugin %s crashed: %v", spec.Plugin, v)}
			}
		}()
		if spec.Heal != nil {
			if err := p.Heal(ctx, env, *spec.Heal); err != nil {
				return plugin.Result{Status: plugin.Infra, Summary: fmt.Sprintf("heal %s: %v", spec.Heal.ID(), err)}
			}
			return plugin.Result{Status: plugin.Passed, Summary: "healed " + spec.Heal.ID()}
		}
		return p.Run(ctx, env, plugin.Job{ID: s.id, Cwd: spec.Cwd, Args: spec.Args, Slots: spec.Slots, Dir: s.paths.JobDir(s.id)})
	}()
	if result.Status == "" {
		result.Status = plugin.Infra
	}
	if s.cancelled && result.Status != plugin.Passed {
		result.Status = plugin.Cancelled
	}
	_ = store.WriteJSON(s.paths.Result(s.id), result)
	now := time.Now().UTC()
	code := result.Status.ExitCode()
	s.st.ExitCode, s.st.FinishedAt, s.st.State = &code, &now, stateOf(result.Status)
	if result.Status != plugin.Passed {
		s.st.KillReason = result.Summary
	}
	s.st.Phase = ""
	s.writeStatus()
	return nil
}
