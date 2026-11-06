package server

import (
	"fmt"
	"regexp"

	"github.com/mr-wheelkers/daleq/internal/model"
)

// GrepChunk is the answer to a logs request with Grep: the matching lines of a job's output.
type GrepChunk struct {
	Text       string      `json:"text"` // one "OFFSET: line" per match
	Matches    int         `json:"matches"`
	Offset     int64       `json:"offset"`
	NextOffset int64       `json:"next_offset"` // where the scan stopped; pass it back as offset to find more
	More       bool        `json:"more"`        // stopped at max_bytes: there may be more matches after next_offset
	Size       int64       `json:"size"`
	State      model.State `json:"state"`
}

// GrepLogs finds the lines of a job's output that match pattern, from offset, returning about maxBytes at most.
func (d *Daemon) GrepLogs(ref, pattern string, offset, maxBytes int64) (GrepChunk, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return GrepChunk{}, fmt.Errorf("%w: grep: %v", ErrBadRequest, err)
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
	r := d.Paths.GrepLog(j.ID, re, offset, maxBytes)
	return GrepChunk{Text: r.Text, Matches: r.Matches, Offset: max(offset, 0), NextOffset: r.Next, More: r.More,
		Size: d.Paths.LogSize(j.ID), State: state}, nil
}
