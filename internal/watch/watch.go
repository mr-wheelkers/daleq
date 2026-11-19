// Package watch reports job events as they happen, one short line each: a job ended (its state, exit code and the
// watchdog's reason), or became ready (its ready_on matched, or a ready probe passed). `daleq watch` prints them; as a Claude Code plugin monitor its
// lines reach the live session as notifications, so an agent hears about a job without asking.
//
// The daemon answers one request per connection and keeps no event stream, so the watcher polls: the list of
// active jobs, and the status of each job that left it. Nothing it needs outlives a daemon restart on the daemon's
// side, so it rides one out by asking again.
package watch

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// Source is the daemon as a watcher reads it.
type Source interface {
	// List returns every active job and the most recently submitted finished ones.
	List() ([]model.View, error)
	// Status returns one job; found is false when the daemon no longer has it.
	Status(id string) (v model.View, found bool, err error)
}

// MaxLines is the most lines one poll prints. Claude Code limits how fast a monitor's lines reach the session
// (2.1.328: about ten at once, then one every two seconds, the rest dropped with a count), so a burst (a
// pipeline's fan-out ending at once) is cut to the failures first and a count of the rest.
const MaxLines = 8

// Watcher follows the jobs in its scope and writes a line per event.
type Watcher struct {
	Scope  *Scope
	Source Source
	Out    io.Writer
	// Started is when the watcher began: what was submitted and finished before it is old and never reported.
	Started time.Time
	// Waited reports events a wait call already returned to its caller too (View.Handed). By default they are
	// left out: the agent that waited has the result, and a second copy would only cost it a turn.
	Waited bool
	// Logf, if set, gets a line when the daemon is lost and when it is back.
	Logf func(format string, args ...any)

	based  bool             // the first list has been read
	cursor int64            // the highest Seq seen: finished jobs above it are new
	jobs   map[string]*seen // jobs followed, by id
	lost   bool             // the daemon did not answer the last poll
}

// seen is where a followed job stands.
type seen struct {
	ready    bool // its ready event is dealt with (reported, handed to a waiter, or older than the watcher)
	readyDue bool // seen ready: reported on the next poll unless a wait takes it first
	doneDue  bool // seen finished: the same
}

type event struct {
	rank int // 0 ended badly, 1 ready, 2 succeeded
	seq  int64
	line string
}

// Run polls every interval until ctx is done or a line cannot be written (the reader is gone). A daemon that does
// not answer is asked again: it may be restarting, or not have been started yet.
func (w *Watcher) Run(ctx context.Context, every time.Duration) error {
	for {
		werr, err := w.Poll()
		if werr != nil {
			return werr
		}
		if (err != nil) != w.lost && w.Logf != nil {
			if err != nil {
				w.Logf("the daemon does not answer (%v); asking again every %s", err, every)
			} else {
				w.Logf("the daemon answers again")
			}
		}
		w.lost = err != nil
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
	}
}

// Poll reads the daemon once and writes the events that are due. writeErr is a failure to write a line; err is a
// failure to read the daemon, after which the next poll picks up where this one stopped.
func (w *Watcher) Poll() (writeErr, err error) {
	if w.jobs == nil {
		w.jobs = map[string]*seen{}
	}
	views, err := w.Source.List()
	if err != nil {
		return nil, err
	}
	var top int64
	for _, v := range views {
		if v.Seq > top {
			top = v.Seq
		}
	}
	if top < w.cursor {
		w.cursor = top // the daemon's store began again (pruned empty, then restarted): its numbering did too
	}
	var events []event
	listed := map[string]bool{}
	for _, v := range views {
		t := w.jobs[v.ID]
		if t == nil {
			fresh := v.Seq > w.cursor
			if !w.based {
				fresh = !v.SubmittedAt.Before(w.Started)
			}
			if !(v.State.Active() || fresh) || !w.Scope.Match(v.Request) {
				continue
			}
			// A job that was ready before the watcher came is not news; one first seen later is.
			t = &seen{ready: !w.based && v.State == model.Ready}
			w.jobs[v.ID] = t
		}
		listed[v.ID] = true
		w.observe(t, v, &events)
	}
	w.based = true
	if top > w.cursor {
		w.cursor = top
	}
	// Followed jobs the list no longer shows have ended: it holds only the newest finished ones.
	for id, t := range w.jobs {
		if listed[id] {
			continue
		}
		v, found, serr := w.Source.Status(id)
		if serr != nil {
			err = serr
			break
		}
		if !found {
			delete(w.jobs, id)
			continue
		}
		w.observe(t, v, &events)
	}
	return w.write(events), err
}

// observe moves a followed job on by what the daemon says about it now. An event is held for one poll before it
// is written: a wait call that was blocked on the job, or arrives a moment after it ended, takes it instead.
func (w *Watcher) observe(t *seen, v model.View, events *[]event) {
	switch {
	case v.State.Terminal():
		if !w.Waited && !v.Handed.Terminal() && !t.doneDue {
			t.doneDue = true
			return
		}
		if w.Waited || !v.Handed.Terminal() {
			rank := 0
			if v.State == model.Succeeded {
				rank = 2
			}
			*events = append(*events, event{rank, v.Seq, Line(v)})
		}
		delete(w.jobs, v.ID)
	case v.State == model.Ready && !t.ready:
		if !w.Waited && v.Handed == "" && !t.readyDue {
			t.readyDue = true
			return
		}
		if w.Waited || v.Handed == "" {
			*events = append(*events, event{1, v.Seq, Line(v)})
		}
		t.ready = true
	}
}

func (w *Watcher) write(events []event) error {
	sort.SliceStable(events, func(a, b int) bool {
		if events[a].rank != events[b].rank {
			return events[a].rank < events[b].rank
		}
		return events[a].seq < events[b].seq
	})
	var rest []event
	if len(events) > MaxLines {
		events, rest = events[:MaxLines-1], events[MaxLines-1:]
	}
	for _, e := range events {
		if _, err := fmt.Fprintln(w.Out, e.line); err != nil {
			return err
		}
	}
	if len(rest) > 0 {
		bad := 0
		for _, e := range rest {
			if e.rank == 0 {
				bad++
			}
		}
		if _, err := fmt.Fprintf(w.Out, "daleq: %d more jobs ended or became ready (%d of them did not succeed). Check daleq_list.\n", len(rest), bad); err != nil {
			return err
		}
	}
	return nil
}

// Line is the one line an event is reported with: which job, what happened, and where to look.
//
//	daleq job 20261119-101502-ab12 (unit tests) failed (exit 1, 42s). Check daleq_status 20261119-101502-ab12.
//	daleq job 20261119-101502-ab12 (api) timed_out: timed out after 30m0s. Check daleq_status 20261119-101502-ab12.
//	daleq job 20261119-101502-ab12 (dev server) ready: ready_on matched, still running. Check daleq_status …
//	daleq job 20261119-101502-ab12 (db) ready: ready_tcp connected, still running. Check daleq_status …
//
// A job the watchdog killed is reported with the watchdog's reason and without its exit code, which is the
// shell's or the signal's and says nothing about the command.
func Line(v model.View) string {
	var b strings.Builder
	fmt.Fprintf(&b, "daleq job %s", v.ID)
	if n := name(v.Request); n != "" {
		fmt.Fprintf(&b, " (%s)", n)
	}
	if v.State == model.Ready {
		// Which check made it ready: ready_on, or a ready probe (model.ReadyNote).
		b.WriteString(" ready: " + model.ReadyNote(v.ReadyBy) + ", still running")
	} else {
		b.WriteString(" " + string(v.State))
		if r := clean(v.KillReason, 160); r != "" && r != string(v.State) {
			b.WriteString(": " + r)
		}
		var facts []string
		if killed := v.State == model.TimedOut || v.State == model.IdleKilled; !killed {
			if v.ExitCode != nil {
				facts = append(facts, fmt.Sprintf("exit %d", *v.ExitCode))
			}
			if v.DurationSec != nil {
				facts = append(facts, (time.Duration(*v.DurationSec+0.5) * time.Second).String())
			}
		}
		if len(facts) > 0 {
			b.WriteString(" (" + strings.Join(facts, ", ") + ")")
		}
	}
	fmt.Fprintf(&b, ". Check daleq_status %s.", v.ID)
	return b.String()
}

// name is what a person would call the job: its label, else its task, plugin or the start of its command.
func name(r model.Request) string {
	switch {
	case r.Label != "":
		return clean(r.Label, 60)
	case r.Task != "":
		return "task " + clean(r.Task, 50)
	case r.Plugin != "":
		return "plugin " + clean(r.Plugin, 50)
	}
	return clean(r.Cmd, 60)
}

// clean makes s safe for a one-line report: one line, no control characters, at most max runes. Labels, commands
// and reasons hold whatever the submitter or the job's output put there.
func clean(s string, max int) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsPrint(r)
	}), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max-1]) + "…"
	}
	return s
}
