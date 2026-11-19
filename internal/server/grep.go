package server

import (
	"fmt"
	"regexp"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/store"
)

// GrepChunk is the answer to a logs request with Grep: the matching lines of a job's output.
type GrepChunk struct {
	Text       string      `json:"text"` // one "OFFSET: line" per match; with context also "OFFSET- line" and "--"
	Matches    int         `json:"matches"`
	Offset     int64       `json:"offset"`
	NextOffset int64       `json:"next_offset"` // where the scan stopped; pass it back as offset to find more
	More       bool        `json:"more"`        // stopped at max_bytes: there may be more matches after next_offset
	Size       int64       `json:"size"`
	State      model.State `json:"state"`
	// What the request asked for beyond the pattern, so a client can tell a daemon that does not know it.
	Before int        `json:"context_before,omitempty"`
	After  int        `json:"context_after,omitempty"`
	Window *LogWindow `json:"window,omitempty"`
}

// GrepLogs finds the lines of a job's output that match pattern, from offset, returning about maxBytes at most.
func (d *Daemon) GrepLogs(ref, pattern string, offset, maxBytes int64) (GrepChunk, error) {
	return d.GrepLogsIn(ref, pattern, offset, maxBytes, LogOptions{})
}

// GrepLogsIn is GrepLogs with lines of context around each match, in a time window, or both.
func (d *Daemon) GrepLogsIn(ref, pattern string, offset, maxBytes int64, o LogOptions) (GrepChunk, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return GrepChunk{}, fmt.Errorf("%w: grep: %v", ErrBadRequest, err)
	}
	if o.Before < 0 || o.After < 0 || o.Before > MaxContext || o.After > MaxContext {
		return GrepChunk{}, fmt.Errorf("%w: context is 0 to %d lines on each side; read further around a match with its offset", ErrBadRequest, MaxContext)
	}
	j, err := d.Resolve(ref)
	if err != nil {
		return GrepChunk{}, err
	}
	d.mu.Lock()
	state := j.State
	d.mu.Unlock()
	if maxBytes <= 0 || maxBytes > 1<<20 {
		maxBytes = 16 * 1024
	}
	size := d.Paths.LogSize(j.ID)
	win, err := d.logWindow(j, o, size)
	if err != nil {
		return GrepChunk{}, err
	}
	offset = max(offset, 0)
	opt := store.GrepOptions{Before: o.Before, After: o.After}
	out := GrepChunk{Offset: offset, NextOffset: offset, State: state, Before: o.Before, After: o.After, Window: win}
	if win != nil {
		offset = min(max(offset, win.From), win.To)
		out.Offset, out.NextOffset, opt.End = offset, offset, win.To
	}
	if win == nil || offset < win.To {
		r := d.Paths.GrepLogIn(j.ID, re, offset, maxBytes, opt)
		out.Text, out.Matches, out.NextOffset, out.More = r.Text, r.Matches, r.Next, r.More
	}
	out.Size = d.Paths.LogSize(j.ID)
	return out, nil
}
