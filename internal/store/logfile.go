package store

// A job's output is one logical stream of bytes, and every offset clients see is an offset into that stream.
// Without a cap the whole stream is output.log. With a cap, output.log keeps the first half of the cap (the head)
// and then stops growing; the rest of the stream goes to tail segments, output.<start>.seg, where <start> is the
// segment's logical offset. Each segment holds a quarter of the cap, and only the newest two are kept, so the
// stream keeps its head and its last quarter to half of the cap. The bytes between the head and the oldest
// segment are dropped: a reader whose offset falls there gets a one-line marker and moves on to the oldest
// segment. Nothing is ever rewritten, so readers in other processes never see offsets shift.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const segSuffix = ".seg"

// segment is one tail file.
type segment struct {
	start int64
	path  string
}

func (p Paths) segPath(id string, start int64) string {
	return filepath.Join(p.JobDir(id), fmt.Sprintf("output.%020d%s", start, segSuffix))
}

// segments lists a job's tail segments, oldest first.
func (p Paths) segments(id string) []segment {
	matches, _ := filepath.Glob(filepath.Join(p.JobDir(id), "output.*"+segSuffix))
	var segs []segment
	for _, m := range matches {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), "output."), segSuffix)
		if start, err := strconv.ParseInt(name, 10, 64); err == nil {
			segs = append(segs, segment{start, m})
		}
	}
	sort.Slice(segs, func(a, b int) bool { return segs[a].start < segs[b].start })
	return segs
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// LogWriter appends a job's output under a size cap. It is not safe for concurrent use.
type LogWriter struct {
	paths   Paths
	id      string
	head    *os.File
	headCap int64 // 0 = no cap: everything goes to output.log
	segCap  int64
	seg     *os.File
	segLeft int64
	written int64 // logical size of the stream
	// leftovers: a dropped segment could not be removed yet (Windows, a reader had it open); retried on rotation
	leftovers bool
	// The time index (logindex.go): idx is written from now's clock, or, with now nil, by Stamp alone.
	idx stamper
	now func() time.Time
}

// OpenLog opens a job's output for appending. capBytes <= 0 means no cap.
func OpenLog(p Paths, id string, capBytes int64) (*LogWriter, error) {
	f, err := os.OpenFile(p.Log(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	// Reopening (a log mirror after a restart) continues at the logical end, segments included.
	w := &LogWriter{paths: p, id: id, head: f, written: p.LogSize(id), now: time.Now}
	w.idx = openStamper(p.LogIndex(id), w.written)
	if capBytes > 0 {
		w.headCap = max(capBytes/2, 1)
		w.segCap = max(capBytes/4, 1)
	}
	return w, nil
}

// Write appends to the stream; it always consumes all of b unless a file operation fails.
func (w *LogWriter) Write(b []byte) (int, error) {
	total := len(b)
	if total > 0 && w.now != nil {
		w.idx.stampNow(w.written, w.now())
	}
	for len(b) > 0 {
		if w.headCap == 0 || w.written < w.headCap {
			n := len(b)
			if w.headCap > 0 && int64(n) > w.headCap-w.written {
				n = int(w.headCap - w.written)
			}
			m, err := w.head.Write(b[:n])
			w.written += int64(m)
			if err != nil {
				return total - len(b) + m, err
			}
			b = b[n:]
			continue
		}
		if w.seg == nil || w.segLeft == 0 {
			if err := w.rotate(); err != nil {
				return total - len(b), err
			}
		}
		n := min(int64(len(b)), w.segLeft)
		m, err := w.seg.Write(b[:n])
		w.written += int64(m)
		w.segLeft -= int64(m)
		if err != nil {
			return total - len(b) + m, err
		}
		b = b[n:]
	}
	return total, nil
}

// Size is the logical size of the stream written so far.
func (w *LogWriter) Size() int64 { return w.written }

// Skip advances the logical offset by n bytes that will never be written: a mirror of a log whose source already
// dropped them. Readers see the skipped range as dropped, exactly as in the source.
func (w *LogWriter) Skip(n int64) {
	if n <= 0 {
		return
	}
	if w.seg != nil {
		w.seg.Close()
		w.seg = nil
	}
	w.written += n
}

// rotate starts a new segment at the current logical offset and drops all but the newest two.
func (w *LogWriter) rotate() error {
	if w.seg != nil {
		w.seg.Close()
		w.seg = nil
	}
	f, err := os.OpenFile(w.paths.segPath(w.id, w.written), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	w.seg, w.segLeft = f, w.segCap
	segs := w.paths.segments(w.id)
	if w.leftovers { // Windows: segments renamed away while a reader still had them open (see removeSegment)
		w.leftovers = false
		stale, _ := filepath.Glob(filepath.Join(w.paths.JobDir(w.id), "output.*"+segSuffix+".del"))
		for _, s := range stale {
			if os.Remove(s) != nil {
				w.leftovers = true
			}
		}
	}
	for i := 0; i < len(segs)-2; i++ {
		if !removeSegment(segs[i].path) {
			w.leftovers = true
		}
	}
	return nil
}

// Close closes the open files.
func (w *LogWriter) Close() error {
	if w.seg != nil {
		w.seg.Close()
	}
	w.idx.close()
	return w.head.Close()
}

// LogSize is the logical size of a job's output so far.
func (p Paths) LogSize(id string) int64 {
	segs := p.segments(id)
	if len(segs) == 0 {
		return fileSize(p.Log(id))
	}
	last := segs[len(segs)-1]
	return last.start + fileSize(last.path)
}

// LogDropped is how many bytes of a job's output were dropped by the cap.
func (p Paths) LogDropped(id string) int64 {
	segs := p.segments(id)
	if len(segs) == 0 {
		return 0
	}
	return max(segs[0].start-fileSize(p.Log(id)), 0)
}

// ReadLog returns up to max bytes (0 = all) of output starting at the logical offset, and the logical offset after
// them. A read never crosses from one file to the next, so callers loop until the offset they want. When offset
// falls in the dropped part, the result is a marker line and the offset of the oldest kept byte.
func (p Paths) ReadLog(id string, offset, max int64) ([]byte, int64, error) {
	for attempt := 0; ; attempt++ {
		data, next, _, err := p.readLogOnce(id, offset, max)
		if errors.Is(err, fs.ErrNotExist) && attempt < 3 {
			continue // a segment was rotated away between listing and opening it
		}
		return data, next, err
	}
}

// readLogOnce reads from one listing of the segments; dropped says the data is the marker line, not output.
func (p Paths) readLogOnce(id string, offset, max int64) (data []byte, next int64, dropped bool, err error) {
	if offset < 0 {
		offset = 0
	}
	headSize := fileSize(p.Log(id))
	segs := p.segments(id)
	if offset < headSize || len(segs) == 0 {
		data, next, err := readFileAt(p.Log(id), offset, max)
		if errors.Is(err, fs.ErrNotExist) && len(segs) == 0 {
			return nil, 0, false, nil // no output yet
		}
		return data, next, false, err
	}
	if offset < segs[0].start {
		// Counted from where this read starts: a reader that falls behind more than once (a follower on a log
		// over its cap) gets one marker per jump, each with the bytes it skipped, not the total dropped so far.
		from := offset
		if from < headSize {
			from = headSize
		}
		marker := fmt.Sprintf("\n[daleq] %d bytes of output dropped here (log cap; max_log_mb)\n", segs[0].start-from)
		return []byte(marker), segs[0].start, true, nil
	}
	for i := len(segs) - 1; i >= 0; i-- {
		if offset >= segs[i].start {
			data, next, err := readFileAt(segs[i].path, offset-segs[i].start, max)
			return data, segs[i].start + next, false, err
		}
	}
	return nil, offset, false, nil // unreachable
}

// ReadLogChunk is ReadLog for copying a log elsewhere: instead of a marker, a read that falls in the dropped part
// returns gap = true, no data, and next = the offset of the oldest kept byte, so the copy can skip the same range.
// The gap is decided by the same listing as the read: a segment rotating away in between must not put the marker
// into the copy as output.
func (p Paths) ReadLogChunk(id string, offset, max int64) (data []byte, next int64, gap bool, err error) {
	for attempt := 0; ; attempt++ {
		data, next, gap, err = p.readLogOnce(id, offset, max)
		if errors.Is(err, fs.ErrNotExist) && attempt < 3 {
			continue
		}
		if gap {
			data = nil
		}
		return data, next, gap, err
	}
}

// readFileAt reads up to max bytes (0 = all) of path from offset, clamped to the file's size.
func readFileAt(path string, offset, max int64) ([]byte, int64, error) {
	f, err := openRead(path)
	if err != nil {
		return nil, offset, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, offset, err
	}
	if offset > fi.Size() {
		offset = fi.Size()
	}
	n := fi.Size() - offset
	if max > 0 && n > max {
		n = max
	}
	buf := make([]byte, n)
	read, err := f.ReadAt(buf, offset)
	if err != nil && read < int(n) && !errors.Is(err, io.EOF) {
		return nil, offset, err
	}
	return buf[:read], offset + int64(read), nil
}

// readRange reads the logical range [from, to), crossing files as needed.
func (p Paths) readRange(id string, from, to int64) []byte {
	var out []byte
	for from < to {
		data, next, err := p.ReadLog(id, from, to-from)
		if err != nil || next <= from {
			break
		}
		out = append(out, data...)
		from = next
	}
	return out
}

// terminalLine is what a terminal shows for a line: a progress bar redraws itself with \r (curl --progress-bar
// writes one 28 KB line of them), so only the text after the last \r is kept. A CRLF ending is dropped.
func terminalLine(l string) string {
	l = strings.TrimSuffix(l, "\r")
	if i := strings.LastIndexByte(l, '\r'); i >= 0 {
		return l[i+1:]
	}
	return l
}

// Bounds of TailLines: a tail goes into tool results, where one minified-JS or progress line must not cost an agent
// hundreds of kilobytes. The full lines stay in the log, for reading by offset.
const (
	TailLineMax = 500      // bytes kept of one line, as grep prints a match
	TailMax     = 8 * 1024 // bytes of the whole tail; the last lines are kept
)

// cutLine shortens a line to TailLineMax bytes (on a UTF-8 boundary), marking the cut.
func cutLine(l string) string {
	if len(l) <= TailLineMax {
		return l
	}
	i := TailLineMax
	for i > 0 && !utf8.RuneStart(l[i]) {
		i--
	}
	return l[:i] + "…"
}

// TailLines returns the last n lines of a job's output (reading at most the last 256 KiB), each cut at TailLineMax
// bytes and at most TailMax bytes in all.
func (p Paths) TailLines(id string, n int) string {
	return p.TailLinesIn(id, n, 0, p.LogSize(id))
}

// TailLinesIn is TailLines of the logical range [from, to) of the output.
func (p Paths) TailLinesIn(id string, n int, from, size int64) string {
	start := max(size-256*1024, from, 0)
	text := strings.TrimRight(string(p.readRange(id, start, size)), "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	if start > max(from, 0) && len(lines) > 1 {
		lines = lines[1:] // the first one is probably cut
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	total, keep := 0, len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		lines[i] = cutLine(terminalLine(lines[i]))
		if total += len(lines[i]) + 1; total > TailMax && i < len(lines)-1 {
			break
		}
		keep = i
	}
	return strings.Join(lines[keep:], "\n")
}

// GrepResult is the outcome of GrepLog.
type GrepResult struct {
	Text    string // one "OFFSET: line" per match; OFFSET is the logical offset of the line's first byte
	Matches int
	Next    int64 // where the scan stopped: pass it back as the offset to find more
	More    bool  // stopped early because the output reached maxBytes
}

// GrepLog scans a job's output from the logical offset for lines matching re, returning at most about maxBytes of
// matches. Lines longer than 64 KiB are matched in 64 KiB pieces; a printed match is cut at 500 bytes.
func (p Paths) GrepLog(id string, re *regexp.Regexp, offset, maxBytes int64) GrepResult {
	return p.GrepLogIn(id, re, offset, maxBytes, GrepOptions{})
}

// GrepOptions widen or narrow GrepLog.
type GrepOptions struct {
	Before, After int   // lines of context to print before and after each match (grep -B, -A)
	End           int64 // stop the scan at this logical offset (0 = the end of the output)
}

// GrepLogIn is GrepLog with options. With context, the lines around a match are "OFFSET- line", and "--" stands
// between groups of lines that do not touch, as in grep -C; groups that touch or overlap are one group. Context
// counts towards maxBytes like the matches: the first match is always printed, with as much of its leading context
// as fits, and a result that stops at maxBytes may stop inside the context after a match (the next scan starts
// there, and does not print the rest of it).
func (p Paths) GrepLogIn(id string, re *regexp.Regexp, offset, maxBytes int64, o GrepOptions) GrepResult {
	const chunk = 64 * 1024
	var out strings.Builder
	res := GrepResult{Next: max(offset, 0)}
	pos := res.Next
	var carry []byte
	carryStart := pos
	entry := func(at int64, sep string, line []byte) string {
		if len(line) > 500 {
			line = append(line[:500:500], "…"...)
		}
		return strconv.FormatInt(at, 10) + sep + string(line) + "\n"
	}
	var (
		before   []string // the lines since the last printed one, o.Before at most: a match prints them first
		beforeAt []int64
		after    int // lines still to print after the last match
		skipped  int // lines not printed since the last printed one
	)
	// emit reports whether the scan may go on.
	emit := func(line []byte, at int64) bool {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if !re.Match(line) {
			if after > 0 {
				e := entry(at, "- ", line)
				if int64(out.Len()+len(e)) > maxBytes {
					res.More, res.Next = true, at
					return false
				}
				out.WriteString(e)
				after--
				return true
			}
			skipped++
			if o.Before > 0 {
				if len(before) == o.Before {
					before, beforeAt = before[1:], beforeAt[1:]
				}
				before, beforeAt = append(before, entry(at, "- ", line)), append(beforeAt, at)
			}
			return true
		}
		e := entry(at, ": ", line)
		lead := ""
		if (o.Before > 0 || o.After > 0) && out.Len() > 0 && skipped > len(before) {
			lead = "--\n" // lines were left out between the last group and this one
		}
		need := len(lead) + len(e)
		for _, b := range before {
			need += len(b)
		}
		if res.Matches > 0 && int64(out.Len()+need) > maxBytes {
			res.More, res.Next = true, at
			if len(before) > 0 {
				res.Next = beforeAt[0] // the next scan finds this match's leading context again
			}
			return false
		}
		for len(before) > 0 && int64(need) > maxBytes {
			need -= len(before[0])
			before = before[1:]
		}
		out.WriteString(lead)
		for _, b := range before {
			out.WriteString(b)
		}
		out.WriteString(e)
		res.Matches++
		before, beforeAt, after, skipped = nil, nil, o.After, 0
		return true
	}
	size := p.LogSize(id)
	if o.End > 0 && o.End < size {
		size = o.End
	}
	for pos < size {
		data, next, err := p.ReadLog(id, pos, min(chunk, size-pos))
		if err != nil || next <= pos {
			break
		}
		if next-pos != int64(len(data)) { // the dropped-output marker: the line before it ended at the gap
			if len(carry) > 0 && !emit(carry, carryStart) {
				return res.done(&out)
			}
			for _, l := range bytes.Split(bytes.Trim(data, "\n"), []byte("\n")) {
				if !emit(l, pos) {
					return res.done(&out)
				}
			}
			carry, carryStart, pos = nil, next, next
			continue
		}
		buf := append(carry, data...)
		start := carryStart
		for {
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				break
			}
			if !emit(buf[:i], start) {
				return res.done(&out)
			}
			start += int64(i) + 1
			buf = buf[i+1:]
		}
		carry, carryStart, pos = append([]byte(nil), buf...), start, next
		if len(carry) >= chunk {
			if !emit(carry, carryStart) {
				return res.done(&out)
			}
			carry, carryStart = nil, pos
		}
	}
	if len(carry) > 0 && !emit(carry, carryStart) {
		return res.done(&out)
	}
	res.Next = pos
	return res.done(&out)
}

func (r GrepResult) done(out *strings.Builder) GrepResult {
	r.Text = out.String()
	return r
}
