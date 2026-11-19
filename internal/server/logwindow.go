package server

import (
	"fmt"
	"strings"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// LogOptions narrow or widen a logs request (Request's Since, Until, CtxBefore and CtxAfter).
type LogOptions struct {
	Since, Until  string // a time window: only the output written then (see parseWhen for the forms)
	Before, After int    // with grep: lines of context before and after each match
}

// MaxContext is the most lines of context a grep prints on one side of a match.
const MaxContext = 100

// LogWindow is the time window of a logs request, as the daemon read it.
type LogWindow struct {
	Since string `json:"since,omitempty"` // RFC 3339, the daemon's time zone
	Until string `json:"until,omitempty"`
	From  int64  `json:"from"` // the output written in the window is the bytes [from, to)
	To    int64  `json:"to"`
	// When the job's first and last output were written, to aim a window that came back empty.
	FirstOutput string `json:"first_output,omitempty"`
	LastOutput  string `json:"last_output,omitempty"`

	closed bool // no later output can fall in the window
}

// whenForms is the end of every error about a time that cannot be read.
const whenForms = "use how long ago (2m, 1h30m), +DURATION after the job started (+90s), " +
	"a time of day (12:03, 12:03:05) or an RFC 3339 time (2026-11-19T12:03:00Z)"

var whenLayouts = []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"}

// parseWhen reads one end of a time window: "2m" or "-2m" is that long before now, "+2m" that long after the job
// started, "12:03" or "12:03:05" a time of day while the job ran (the latest such time between its start and its
// end, or now; else the one nearest to the run), and anything else a full time, RFC 3339 or without a zone (then
// in now's zone). The result is cut to the whole second, which is as fine as a log's time index is.
func parseWhen(name, s string, now time.Time, j *model.Job) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	bad := func(why string) (time.Time, error) {
		return time.Time{}, fmt.Errorf("%w: %s: cannot read %q%s: %s", ErrBadRequest, name, s, why, whenForms)
	}
	loc := now.Location()
	start, end := j.SubmittedAt, now
	if j.StartedAt != nil {
		start = *j.StartedAt
	}
	if j.FinishedAt != nil {
		end = *j.FinishedAt
	}
	if rest, ok := strings.CutPrefix(s, "+"); ok {
		dur, err := time.ParseDuration(rest)
		if err != nil || dur < 0 {
			return bad("")
		}
		if j.StartedAt == nil {
			return time.Time{}, fmt.Errorf("%w: %s: %s counts from the job's start, and %s has not started", ErrBadRequest, name, s, j.ID)
		}
		return start.Add(dur).In(loc).Truncate(time.Second), nil
	}
	if dur, err := time.ParseDuration(strings.TrimPrefix(s, "-")); err == nil {
		if dur < 0 {
			return bad("")
		}
		return now.Add(-dur).Truncate(time.Second), nil
	}
	for _, layout := range []string{"15:04:05", "15:04"} {
		t, err := time.Parse(layout, s)
		if err != nil {
			continue
		}
		start, end = start.In(loc), end.In(loc)
		var nearest time.Time
		var dist time.Duration = -1
		// From the day after the end back to the day before the start: the first one inside the run is the latest.
		for day := 1; ; day-- {
			y, m, d := end.Date()
			c := time.Date(y, m, d+day, t.Hour(), t.Minute(), t.Second(), 0, loc)
			away := max(start.Truncate(time.Minute).Sub(c), c.Sub(end), 0)
			if away == 0 {
				return c, nil
			}
			if dist < 0 || away < dist {
				nearest, dist = c, away
			}
			if c.Before(start.Add(-24 * time.Hour)) {
				return nearest, nil
			}
		}
	}
	for _, layout := range whenLayouts {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t.In(loc).Truncate(time.Second), nil
		}
	}
	return bad("")
}

// logWindow resolves the window of a logs request on a job whose output is size bytes long; nil without one.
func (d *Daemon) logWindow(j *model.Job, o LogOptions, size int64) (*LogWindow, error) {
	if o.Since == "" && o.Until == "" {
		return nil, nil
	}
	d.mu.Lock()
	job := *j
	d.mu.Unlock()
	now := d.Now()
	since, err := parseWhen("since", o.Since, now, &job)
	if err != nil {
		return nil, err
	}
	until, err := parseWhen("until", o.Until, now, &job)
	if err != nil {
		return nil, err
	}
	w := &LogWindow{}
	if !since.IsZero() {
		w.Since = since.Format(time.RFC3339)
	}
	if !until.IsZero() {
		w.Until = until.Format(time.RFC3339)
		w.closed = until.Before(now.Add(-time.Second))
	}
	if !since.IsZero() && !until.IsZero() && until.Before(since) {
		return nil, fmt.Errorf("%w: since (%s) is after until (%s)", ErrBadRequest, w.Since, w.Until)
	}
	if size == 0 {
		return w, nil
	}
	// The size was read before the index: every byte counted in it has its entry by now.
	stamps, ok := d.Paths.LogStamps(job.ID)
	if !ok {
		return nil, fmt.Errorf("%w: the output of %s has no times (it was written by a daleq older than since/until), "+
			"so a time window cannot pick its lines; read it by offset, tail or grep instead", ErrBadRequest, job.ID)
	}
	w.From, w.To = d.Paths.WindowRange(job.ID, stamps, since, until, size)
	first, last := store.LogSpan(stamps)
	w.FirstOutput, w.LastOutput = first.In(now.Location()).Format(time.RFC3339), last.In(now.Location()).Format(time.RFC3339)
	if w.To < size {
		w.closed = true
	}
	return w, nil
}

// stampPieces says when each piece of an own-home node's output was written, cutting a piece where the job's time
// index starts a new entry, so the coordinator's copy of the log gets the same index. The index is read after the
// output: an entry is written before its bytes.
func stampPieces(p store.Paths, id string, pieces []LogPiece) []LogPiece {
	stamps, ok := p.LogStamps(id)
	if !ok || len(pieces) == 0 {
		return pieces
	}
	out := make([]LogPiece, 0, len(pieces))
	for _, piece := range pieces {
		if piece.Gap > 0 {
			out = append(out, piece)
			continue
		}
		store.SplitByStamps(stamps, piece.Offset, piece.Data, func(off int64, part []byte, at store.LogStamp) {
			out = append(out, LogPiece{Offset: off, Data: part, At: at.Sec, Width: at.Width})
		})
	}
	return out
}
