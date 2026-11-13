package server

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/proc"
)

// Check-ins: a server (or any job with Request.CheckInSec) is asked about after running that long: is it still
// needed? The submitting Claude Code session is resumed headlessly with the question and answers KEEP or STOP;
// daleq keep (daleq_keep) answers too. Kept, it is asked again CheckInSec later; with no answer within
// CheckInGraceSec it is stopped. A dev server used for an hour and then forgotten no longer runs all day.

// checkInAsk runs the question; a variable for tests.
var checkInAsk = askSession

// checkInAskTimeout bounds one headless resume of the session (a whole agent turn).
const checkInAskTimeout = 10 * time.Minute

func checkInInterval(r model.Request) time.Duration {
	if r.CheckInSec == nil || *r.CheckInSec <= 0 {
		return 0
	}
	return time.Duration(*r.CheckInSec) * time.Second
}

// CheckInGrace is how long an asked job waits for an answer (a variable for tests).
var CheckInGrace = time.Duration(model.CheckInGraceSec) * time.Second

// checkInsLocked asks about jobs that are due and stops those that were not kept in time.
func (d *Daemon) checkInsLocked(now time.Time) {
	for _, j := range d.jobs {
		every := checkInInterval(j.Request)
		if every == 0 || (j.State != model.Running && j.State != model.Ready) || j.StartedAt == nil || j.CancelRequested {
			continue
		}
		if j.CheckIn != nil && j.CheckIn.AskedAt != nil {
			if c := j.CheckIn; c.StopAt != nil && !now.Before(*c.StopAt) {
				c = writableCheckIn(j)
				c.Stopped = fmt.Sprintf("stopped: not confirmed still needed (asked at %s, no answer in %s; daleq keep %s keeps a job, check_in_sec 0 never asks)",
					c.AskedAt.Local().Format("15:04"), CheckInGrace.Round(time.Minute), j.ID)
				j.CancelRequested = true
				j.AddEvent(now, "%s", c.Stopped)
				d.saveLocked(j)
				d.notifyLocked()
			}
			continue
		}
		since := *j.StartedAt
		if j.CheckIn != nil && j.CheckIn.KeptAt != nil {
			since = *j.CheckIn.KeptAt
		}
		if now.Sub(since) < every {
			continue
		}
		c := writableCheckIn(j)
		asked, stop := now.UTC(), now.UTC().Add(CheckInGrace)
		c.AskedAt, c.StopAt, c.Answer = &asked, &stop, ""
		c.Asked++
		if j.Request.Session == "" {
			c.Answer = "no session to ask (submitted without one)"
			j.AddEvent(now, "still needed? no session to ask; stopped at %s unless kept (daleq keep %s)", stop.Local().Format("15:04"), j.ID)
		} else {
			j.AddEvent(now, "still needed? asked session %s; stopped at %s unless kept", j.Request.Session, stop.Local().Format("15:04"))
			go d.runCheckIn(j.ID, asked, j.Request.Session, d.checkInQuestion(j, now, stop), d.checkInDir(j))
		}
		d.saveLocked(j)
		d.notifyLocked()
	}
}

func (d *Daemon) checkInDir(j *model.Job) string {
	if fi, err := os.Stat(j.Request.Cwd); err == nil && fi.IsDir() {
		return j.Request.Cwd // claude --resume finds the session by its project directory
	}
	return d.Paths.Root
}

func (d *Daemon) checkInQuestion(j *model.Job, now, stop time.Time) string {
	what := j.Request.Cmd
	if j.Request.Label != "" {
		what = j.Request.Label + ": " + what
	}
	if len(what) > 200 {
		what = what[:200] + "…"
	}
	return fmt.Sprintf("daleq: job %s (%s) has run for %s (state %s). Is it still needed? "+
		"Answer with the single word KEEP to keep it (daleq asks again in %s) or STOP to stop it now. "+
		"Without an answer it is stopped at %s.",
		j.ID, what, now.Sub(*j.StartedAt).Round(time.Minute), j.State,
		checkInInterval(j.Request).Round(time.Minute), stop.Local().Format("15:04"))
}

// askSession resumes a Claude Code session headlessly with a question and returns its answer.
func askSession(ctx context.Context, session, question, dir string) (string, error) {
	c := exec.CommandContext(ctx, "claude", "--resume", session, "-p", question) // hidden by NewGroup below
	c.Dir = dir
	c.Env = append(os.Environ(), "DALEQ_HOOK=off")
	proc.NewGroup(c)
	c.Cancel = func() error { proc.Kill(c.Process.Pid); return nil } // the whole tree, not just claude
	out, err := c.Output()
	return string(out), err
}

// runCheckIn asks one question and applies the answer, if the question is still open when it comes.
func (d *Daemon) runCheckIn(id string, asked time.Time, session, question, dir string) {
	ctx, cancel := context.WithTimeout(context.Background(), checkInAskTimeout)
	defer cancel()
	out, err := checkInAsk(ctx, session, question, dir)
	d.mu.Lock()
	defer d.mu.Unlock()
	j := d.jobs[id]
	if j == nil || j.CheckIn == nil || j.CheckIn.AskedAt == nil || !j.CheckIn.AskedAt.Equal(asked) || j.State.Terminal() {
		return // answered another way, or over
	}
	now := d.Now()
	c := writableCheckIn(j)
	words := strings.Fields(strings.ToUpper(out))
	has := func(w string) bool {
		for _, x := range words {
			if strings.Trim(x, ".,!*`'\"") == w {
				return true
			}
		}
		return false
	}
	switch {
	case err != nil:
		c.Answer = "could not ask the session: " + firstLine(err.Error())
		j.AddEvent(now, "check-in: %s", c.Answer)
	case has("STOP") && !has("KEEP"):
		c.Answer = "STOP"
		c.Stopped = "stopped: the session said it is no longer needed"
		j.CancelRequested = true
		j.AddEvent(now, "check-in: %s", c.Stopped)
	case has("KEEP"):
		d.keepLocked(j, now, "the session")
	default:
		c.Answer = "no KEEP or STOP in the answer: " + firstLine(out)
		j.AddEvent(now, "check-in: %s", c.Answer)
	}
	d.saveLocked(j)
	d.notifyLocked()
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// writableCheckIn gives the job a copy of its check-in state to change: views handed out share the old one.
func writableCheckIn(j *model.Job) *model.CheckInState {
	c := &model.CheckInState{}
	if j.CheckIn != nil {
		*c = *j.CheckIn
	}
	j.CheckIn = c
	return c
}

func (d *Daemon) keepLocked(j *model.Job, now time.Time, by string) {
	c := writableCheckIn(j)
	t := now.UTC()
	c.KeptAt, c.AskedAt, c.StopAt, c.Answer = &t, nil, nil, "KEEP"
	next := ""
	if every := checkInInterval(j.Request); every > 0 {
		next = fmt.Sprintf("; asked again at %s", t.Add(every).Local().Format("15:04"))
	}
	j.AddEvent(now, "kept by %s%s", by, next)
}

// Keep confirms that a job is still needed: an open check-in question is answered, and the next one is a full
// interval away.
func (d *Daemon) Keep(ref string) (model.View, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j, err := d.resolveLocked(ref)
	if err != nil {
		return model.View{}, err
	}
	if j.State.Terminal() {
		return model.View{}, fmt.Errorf("%w: job %s already ended (%s)", ErrBadRequest, j.ID, j.State)
	}
	if j.CancelRequested {
		return model.View{}, fmt.Errorf("%w: job %s is already being stopped", ErrBadRequest, j.ID)
	}
	d.keepLocked(j, d.Now(), "daleq keep")
	d.saveLocked(j)
	d.notifyLocked()
	return d.viewLocked(j), nil
}
