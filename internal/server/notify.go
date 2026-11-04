package server

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/mr-wheelkers/claude-the-dispatcher/internal/model"
	"github.com/mr-wheelkers/claude-the-dispatcher/internal/proc"
)

// ClaudePreset resumes the submitting Claude Code session headlessly with a one-line report. It fails (and is
// retried) while the session is rate-limited.
const ClaudePreset = `claude --resume "$TASKD_SESSION" -p "taskd job $TASKD_ID${TASKD_LABEL:+ ($TASKD_LABEL)} finished: $TASKD_STATE (exit $TASKD_EXIT). $TASKD_KILL_REASON Check it with taskd_status $TASKD_ID before continuing."`

const (
	notifyMaxAttempts = 10
	notifyTimeout     = 2 * time.Minute
)

// notifyBackoff is the wait before attempt n+1: 1, 2, 4, … minutes, at most 30.
func notifyBackoff(attempts int) time.Duration {
	d := time.Minute << uint(attempts-1)
	if attempts > 6 || d > 30*time.Minute {
		d = 30 * time.Minute
	}
	return d
}

func notifyCommand(r model.Request) string {
	if r.Notify == "claude" {
		return ClaudePreset
	}
	return r.Notify
}

// armNotifyLocked schedules the callback of a job that just finished.
func (d *Daemon) armNotifyLocked(j *model.Job, now time.Time) {
	if j.Request.Notify == "" || j.Notify != nil {
		return
	}
	t := now.UTC()
	j.Notify = &model.NotifyState{NextAt: &t}
}

// notifyDueLocked starts every callback that is due and not already running.
func (d *Daemon) notifyDueLocked(now time.Time) {
	for _, j := range d.jobs {
		n := j.Notify
		if n == nil || n.DoneAt != nil || n.GaveUp || n.NextAt == nil || n.NextAt.After(now) || d.notifying[j.ID] {
			continue
		}
		d.notifying[j.ID] = true
		env := d.notifyEnv(j)
		cmdline := notifyCommand(j.Request)
		dir := j.Request.Cwd
		go d.runNotify(j.ID, cmdline, dir, env)
	}
}

func (d *Daemon) notifyEnv(j *model.Job) []string {
	exit := ""
	if j.ExitCode != nil {
		exit = strconv.Itoa(*j.ExitCode)
	}
	return append(os.Environ(),
		"TASKD_ID="+j.ID, "TASKD_STATE="+string(j.State), "TASKD_EXIT="+exit, "TASKD_KILL_REASON="+j.KillReason,
		"TASKD_LABEL="+j.Request.Label, "TASKD_CMD="+j.Request.Cmd, "TASKD_LOG="+d.Paths.Log(j.ID),
		"TASKD_SESSION="+j.Request.Session, "TASKD_HOOK=off")
}

func (d *Daemon) runNotify(id, cmdline, dir string, env []string) {
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	c := proc.Shell(cmdline)
	c.Dir, c.Env = dir, env
	proc.NewGroup(c)
	devnull, _ := os.Open(os.DevNull)
	if devnull != nil {
		defer devnull.Close()
		c.Stdin = devnull
	}
	var err error
	if err = c.Start(); err == nil {
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		select {
		case err = <-done:
		case <-ctx.Done():
			proc.Kill(c.Process.Pid)
			<-done
			err = fmt.Errorf("timed out after %s", notifyTimeout)
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.notifying, id)
	j := d.jobs[id]
	if j == nil || j.Notify == nil {
		return
	}
	now := d.Now()
	n := j.Notify
	n.Attempts++
	if err == nil {
		t := now.UTC()
		n.DoneAt, n.NextAt, n.Error = &t, nil, ""
		j.AddEvent(now, "notified (attempt %d)", n.Attempts)
	} else {
		n.Error = err.Error()
		if n.Attempts >= notifyMaxAttempts {
			n.GaveUp, n.NextAt = true, nil
			j.AddEvent(now, "notify gave up after %d attempts: %v", n.Attempts, err)
		} else {
			next := now.Add(notifyBackoff(n.Attempts)).UTC()
			n.NextAt = &next
			j.AddEvent(now, "notify failed (attempt %d): %v; retrying at %s", n.Attempts, err, next.Format(time.RFC3339))
		}
	}
	d.saveLocked(j)
}
