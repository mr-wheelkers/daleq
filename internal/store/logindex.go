package store

// A job's output has no timestamps of its own, so the time a byte was written is kept beside it: output.idx, one
// "OFFSET SECOND [WIDTH]" line per entry. An entry says that the bytes from the logical OFFSET up to the next entry
// were written during the WIDTH seconds (1 when left out) that start at the unix time SECOND. The log writer adds
// an entry, before the bytes it describes, when output arrives in a new second, so a silent job adds nothing. After
// every stampBand entries (about 0.4 MB) the seconds are counted in twice as coarse steps, so the index grows by
// one such band per doubling of the run time: a job that prints every second for a week has about 2 MB of it.
//
// The index always starts with the stream (offset 0). A log that already has output and no index was written by a
// daleq without one, and stays without: a time window on it is refused, never guessed.

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// stampBand is how many index entries are written before the step doubles.
const stampBand = 16384

// LogStamp is one entry of a job's time index.
type LogStamp struct {
	Off   int64 // logical offset of the first byte written then
	Sec   int64 // unix time; 0 = not known (a copy fed by a node without an index)
	Width int64 // seconds the entry covers
}

// LogIndex is the path of a job's time index.
func (p Paths) LogIndex(id string) string { return filepath.Join(p.JobDir(id), "output.idx") }

// stamper is the index side of a LogWriter.
type stamper struct {
	path    string
	f       *os.File
	off     bool // no index for this log: it had output before it had an index
	cut     bool // the file ends in half a line (a crash while writing it)
	last    LogStamp
	entries int
}

// openStamper continues the index of a log that is logSize bytes long.
func openStamper(path string, logSize int64) stamper {
	s := stamper{path: path}
	stamps, cut := readStamps(path)
	if len(stamps) == 0 {
		s.off = logSize > 0
		return s
	}
	s.entries, s.last, s.cut = len(stamps), stamps[len(stamps)-1], cut
	return s
}

// stamp records that the bytes from off on were written at sec, unless the last entry says so already. A failed
// write is tried again with the next output.
func (s *stamper) stamp(off, sec, width int64) {
	if s.off || (s.entries > 0 && sec == s.last.Sec && (width == s.last.Width || sec == 0)) {
		return
	}
	if s.entries == 0 && (sec == 0 || off != 0) {
		// Nothing known about the start of the stream. Later entries would leave it undated, so there are none.
		s.off = off != 0
		return
	}
	if s.f == nil {
		f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		s.f = f
		if s.cut {
			_, _ = f.WriteString(" ? ?\n") // the half line may look like an entry: this makes it none
		}
	}
	line := strconv.FormatInt(off, 10) + " " + strconv.FormatInt(sec, 10)
	if width != 1 {
		line += " " + strconv.FormatInt(width, 10)
	}
	if _, err := s.f.WriteString(line + "\n"); err != nil {
		return
	}
	s.last = LogStamp{off, sec, width}
	s.entries++
}

// stampNow is stamp by this machine's clock, in the step the index has reached.
func (s *stamper) stampNow(off int64, now time.Time) {
	width := int64(1) << min(s.entries/stampBand, 30)
	sec := now.Unix() / width * width
	if s.entries > 0 && sec <= s.last.Sec {
		return // the same step; or the clock went back: such output counts as written at the last entry's time
	}
	s.stamp(off, sec, width)
}

func (s *stamper) close() {
	if s.f != nil {
		s.f.Close()
	}
}

// OpenMirror is OpenLog for a copy of a log written on another machine. The times in its index come from the
// source, through Stamp, and never from this machine's clock.
func OpenMirror(p Paths, id string, capBytes int64) (*LogWriter, error) {
	w, err := OpenLog(p, id, capBytes)
	if err == nil {
		w.now = nil
	}
	return w, err
}

// Stamp says when the source wrote the bytes that the mirror writes next (sec 0 = the source did not say).
func (w *LogWriter) Stamp(sec, width int64) {
	if sec <= 0 {
		sec, width = 0, 0
	}
	w.idx.stamp(w.written, sec, width)
}

// readStamps reads an index file (no entries when there is none); cut says its last line has no end, and is not
// read: half a number is another number.
func readStamps(path string) (stamps []LogStamp, cut bool) {
	data, err := readFile(path)
	if err != nil {
		return nil, false
	}
	cut = len(data) > 0 && data[len(data)-1] != '\n'
	lines := bytes.Split(data, []byte("\n"))
	for _, line := range lines[:len(lines)-1] {
		fields := bytes.Fields(line)
		if len(fields) < 2 || len(fields) > 3 {
			continue
		}
		st := LogStamp{Width: 1}
		var e1, e2, e3 error
		st.Off, e1 = strconv.ParseInt(string(fields[0]), 10, 64)
		st.Sec, e2 = strconv.ParseInt(string(fields[1]), 10, 64)
		if len(fields) == 3 {
			st.Width, e3 = strconv.ParseInt(string(fields[2]), 10, 64)
		}
		if e1 != nil || e2 != nil || e3 != nil || (len(stamps) > 0 && st.Off < stamps[len(stamps)-1].Off) {
			continue
		}
		stamps = append(stamps, st)
	}
	return stamps, cut
}

// LogStamps is a job's time index. ok is false when the output cannot be dated: there is no index, or part of the
// output is not covered by it. Read the log's size (or the bytes themselves) first and the index after: an entry is
// written before its bytes, so every byte read by then has its entry.
func (p Paths) LogStamps(id string) (stamps []LogStamp, ok bool) {
	stamps, _ = readStamps(p.LogIndex(id))
	if len(stamps) == 0 || stamps[0].Off != 0 {
		return nil, false
	}
	for _, s := range stamps {
		if s.Sec <= 0 {
			return nil, false
		}
	}
	return stamps, true
}

// StampAt is the entry that covers the logical offset (the zero LogStamp when none does).
func StampAt(stamps []LogStamp, off int64) LogStamp {
	var at LogStamp
	for _, s := range stamps {
		if s.Off > off {
			break
		}
		at = s
	}
	return at
}

// SplitByStamps cuts data, which starts at the logical offset off, where the index starts a new entry, and calls
// each with every part and the entry that covers it.
func SplitByStamps(stamps []LogStamp, off int64, data []byte, each func(off int64, part []byte, at LogStamp)) {
	at := StampAt(stamps, off)
	for _, s := range stamps {
		if s.Off <= off {
			continue
		}
		if s.Off >= off+int64(len(data)) {
			break
		}
		n := s.Off - off
		each(off, data[:n], at)
		off, data, at = s.Off, data[n:], s
	}
	if len(data) > 0 {
		each(off, data, at)
	}
}

// LogSpan is the time of the first and of the last entry of an index.
func LogSpan(stamps []LogStamp) (first, last time.Time) {
	if len(stamps) == 0 {
		return
	}
	return time.Unix(stamps[0].Sec, 0), time.Unix(stamps[len(stamps)-1].Sec, 0)
}

// windowScan is how far WindowRange looks for the start or the end of a line: as long as GrepLog's longest piece.
const windowScan = 64 * 1024

// WindowRange is the logical range [from, to) of the output, size bytes long, written between since and until (a
// zero time leaves that side open). Both ends are whole seconds wide, as the index is, and the range is widened to
// whole lines: a line is in it when any part of the line was written in the window.
func (p Paths) WindowRange(id string, stamps []LogStamp, since, until time.Time, size int64) (from, to int64) {
	from, to = size, size
	first := len(stamps)
	for i, s := range stamps {
		if since.IsZero() || time.Unix(s.Sec+s.Width, 0).After(since) {
			from, first = min(s.Off, size), i
			break
		}
	}
	for _, s := range stamps[first:] {
		if !until.IsZero() && time.Unix(s.Sec, 0).After(until) {
			to = min(s.Off, size)
			break
		}
	}
	if to <= from {
		return from, from
	}
	return p.lineStart(id, from), p.lineEnd(id, to, size)
}

// lineStart is the start of the line that holds the byte at off, looking back windowScan at most. The first byte
// after dropped output starts a line.
func (p Paths) lineStart(id string, off int64) int64 {
	start := off
	if off <= windowScan {
		start = 0 // the search reaches the start of the stream, which starts a line
	}
	for pos := max(off-windowScan, 0); pos < off; {
		data, next, err := p.ReadLog(id, pos, off-pos)
		if err != nil || next <= pos {
			break
		}
		if next-pos != int64(len(data)) { // the dropped-output marker
			if next > off {
				return off
			}
			start, pos = next, next
			continue
		}
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			start = pos + int64(i) + 1
		}
		pos = next
	}
	return start
}

// lineEnd is the end of the line that holds the byte before to (the start of the next line), looking ahead
// windowScan at most. A line also ends where dropped output begins.
func (p Paths) lineEnd(id string, to, size int64) int64 {
	if to <= 0 || to >= size {
		return min(max(to, 0), size)
	}
	if b, next, err := p.ReadLog(id, to-1, 1); err != nil || next != to || len(b) != 1 || b[0] == '\n' {
		return to
	}
	limit := min(to+windowScan, size)
	for pos := to; pos < limit; {
		data, next, err := p.ReadLog(id, pos, limit-pos)
		if err != nil || next <= pos {
			break
		}
		if next-pos != int64(len(data)) {
			return pos
		}
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return pos + int64(i) + 1
		}
		pos = next
	}
	if limit == size {
		return size // the last line is still being written
	}
	return to
}
