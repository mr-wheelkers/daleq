package server

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// claudeReport is the one-line report the "claude" notify preset resumes the submitting session with.
func claudeReport(j *model.Job) string {
	label := ""
	if j.Request.Label != "" {
		label = " (" + j.Request.Label + ")"
	}
	exit := ""
	if j.ExitCode != nil {
		exit = strconv.Itoa(*j.ExitCode)
	}
	kill := ""
	if j.KillReason != "" {
		kill = j.KillReason + ". "
	}
	return fmt.Sprintf("daleq job %s%s finished: %s (exit %s). %sCheck it with daleq_status %s before continuing.",
		j.ID, label, j.State, exit, kill, j.ID)
}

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

// notifyCommand is the callback of a finished job. The "claude" preset resumes the submitting Claude Code session
// headlessly with a one-line report (it fails, and is retried, while the session is rate-limited). It runs claude
// directly, with no shell, so it works the same under sh and cmd.exe and no job text needs quoting.
func notifyCommand(j *model.Job) *exec.Cmd {
	if j.Request.Notify == "claude" {
		return exec.Command("claude", "--resume", j.Request.Session, "-p", claudeReport(j)) // hidden by NewGroup in runNotify
	}
	return proc.Shell(j.Request.Notify)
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
		c := notifyCommand(j)
		dir := j.Request.Cwd
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			dir = d.Paths.Root // submitted from another machine: its directory is not here
		}
		go d.runNotify(j.ID, c, dir, env)
	}
}

func (d *Daemon) notifyEnv(j *model.Job) []string {
	exit := ""
	if j.ExitCode != nil {
		exit = strconv.Itoa(*j.ExitCode)
	}
	return append(os.Environ(),
		"DALEQ_ID="+j.ID, "DALEQ_STATE="+string(j.State), "DALEQ_EXIT="+exit, "DALEQ_KILL_REASON="+j.KillReason,
		"DALEQ_LABEL="+j.Request.Label, "DALEQ_CMD="+j.Request.Cmd, "DALEQ_LOG="+d.Paths.Log(j.ID),
		"DALEQ_SESSION="+j.Request.Session, "DALEQ_HOOK=off")
}

func (d *Daemon) runNotify(id string, c *exec.Cmd, dir string, env []string) {
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	c.Dir, c.Env = dir, env
	proc.NewGroup(c)
	devnull, _ := os.Open(os.DevNull)
	if devnull != nil {
		defer devnull.Close()
		c.Stdin = devnull
	}
	var err error
	if err = c.Start(); err == nil {
		if err = proc.Started(c); err != nil {
			_ = c.Wait()
		}
	}
	if err == nil {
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
