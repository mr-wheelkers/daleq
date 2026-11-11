package store

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func newJob(t *testing.T) Paths {
	t.Helper()
	p := Paths{Root: t.TempDir()}
	if err := os.MkdirAll(p.JobDir("j"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// stream is numbered lines, so any byte's place in the stream is recognisable.
func stream(lines int) []byte {
	var b bytes.Buffer
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&b, "line %05d\n", i) // 11 bytes
	}
	return b.Bytes()
}

// writeChunks writes data in uneven chunks, as a pipe would deliver it.
func writeChunks(t *testing.T, w *LogWriter, data []byte) {
	t.Helper()
	for i, n := 0, 1; i < len(data); n = n%97 + 13 {
		end := min(i+n, len(data))
		if k, err := w.Write(data[i:end]); err != nil || k != end-i {
			t.Fatalf("write: %d, %v", k, err)
		}
		i = end
	}
}

// readAll follows the log from offset 0 the way `daleq logs --follow` does.
func readAll(t *testing.T, p Paths, max int64) (string, int64) {
	t.Helper()
	var out []byte
	off := int64(0)
	for i := 0; i < 100000; i++ {
		data, next, err := p.ReadLog("j", off, max)
		if err != nil {
			t.Fatal(err)
		}
		if next == off {
			return string(out), off
		}
		out = append(out, data...)
		off = next
	}
	t.Fatal("no end")
	return "", 0
}

func TestUncappedLogIsOneFile(t *testing.T) {
	p := newJob(t)
	w, err := OpenLog(p, "j", 0)
	if err != nil {
		t.Fatal(err)
	}
	data := stream(5000)
	writeChunks(t, w, data)
	w.Close()
	if got, _ := os.ReadFile(p.Log("j")); !bytes.Equal(got, data) {
		t.Fatal("output.log differs from the stream")
	}
	if len(p.segments("j")) != 0 || p.LogDropped("j") != 0 || p.LogSize("j") != int64(len(data)) {
		t.Fatalf("segments %v dropped %d size %d", p.segments("j"), p.LogDropped("j"), p.LogSize("j"))
	}
	if got, _ := readAll(t, p, 1000); got != string(data) {
		t.Fatal("read differs")
	}
}

func TestCappedLogKeepsHeadAndTail(t *testing.T) {
	p := newJob(t)
	const capBytes = 4000 // head 2000, segments of 1000
	w, err := OpenLog(p, "j", capBytes)
	if err != nil {
		t.Fatal(err)
	}
	data := stream(2000) // 22000 bytes
	writeChunks(t, w, data)
	w.Close()

	size := int64(len(data))
	if p.LogSize("j") != size {
		t.Fatalf("logical size %d, want %d", p.LogSize("j"), size)
	}
	if got, _ := os.ReadFile(p.Log("j")); !bytes.Equal(got, data[:2000]) {
		t.Fatalf("head is %d bytes, not the first 2000 of the stream", len(got))
	}
	segs := p.segments("j")
	if len(segs) != 2 {
		t.Fatalf("%d segments kept, want 2", len(segs))
	}
	var onDisk int64
	for _, s := range segs {
		got, _ := os.ReadFile(s.path)
		if !bytes.Equal(got, data[s.start:s.start+int64(len(got))]) {
			t.Fatalf("segment at %d holds the wrong bytes", s.start)
		}
		onDisk += int64(len(got))
	}
	if onDisk > capBytes/2 || onDisk < capBytes/4 {
		t.Fatalf("tail on disk %d bytes", onDisk)
	}
	dropped := p.LogDropped("j")
	if dropped != segs[0].start-2000 || dropped <= 0 {
		t.Fatalf("dropped %d", dropped)
	}

	// A follower reading from 0 gets the head, one marker, then the tail through to the end.
	got, end := readAll(t, p, 700)
	if end != size {
		t.Fatalf("follower ended at %d, want %d", end, size)
	}
	marker := fmt.Sprintf("\n[daleq] %d bytes of output dropped here", dropped)
	i := strings.Index(got, marker)
	if i != 2000 || strings.Count(got, "[daleq]") != 1 {
		t.Fatalf("marker at %d: %q", i, got[1990:2100])
	}
	if !strings.HasPrefix(got, string(data[:2000])) || !strings.HasSuffix(got, string(data[segs[0].start:])) {
		t.Fatal("head or tail missing from the followed output")
	}

	// Offsets inside a kept segment read exactly the stream's bytes there.
	off := size - 55
	b, next, err := p.ReadLog("j", off, 0)
	if err != nil || next != size || string(b) != string(data[off:]) {
		t.Fatalf("read at %d: %q next %d err %v", off, b, next, err)
	}
	// An offset past the end is clamped.
	if b, next, _ := p.ReadLog("j", size+100, 0); len(b) != 0 || next != size {
		t.Fatalf("past end: %q %d", b, next)
	}

	tail := p.TailLines("j", 3)
	if tail != "line 01997\nline 01998\nline 01999" {
		t.Fatalf("tail %q", tail)
	}
}

func TestReadLogBeforeAnyOutput(t *testing.T) {
	p := newJob(t)
	if b, next, err := p.ReadLog("j", 0, 0); err != nil || len(b) != 0 || next != 0 {
		t.Fatalf("%q %d %v", b, next, err)
	}
	if p.LogSize("j") != 0 || p.TailLines("j", 5) != "" {
		t.Fatal("empty job reports output")
	}
}

func TestTailLinesShowsWhatATerminalWould(t *testing.T) {
	p := newJob(t)
	w, err := OpenLog(p, "j", 0)
	if err != nil {
		t.Fatal(err)
	}
	bar := strings.Repeat("##########  10%\r", 2000) + "####################  100.0%\n"
	w.Write([]byte("downloading\r\n" + bar + "done\n"))
	w.Close()
	if got := p.TailLines("j", 30); got != "downloading\n####################  100.0%\ndone" {
		t.Fatalf("%q", got)
	}
}

func TestGrepLog(t *testing.T) {
	p := newJob(t)
	w, err := OpenLog(p, "j", 0)
	if err != nil {
		t.Fatal(err)
	}
	data := stream(5000)
	writeChunks(t, w, data)
	w.Close()
	re := regexp.MustCompile(`line 0(0007|1234|4999)$`)
	r := p.GrepLog("j", re, 0, 1<<20)
	if r.Matches != 3 || r.More || r.Next != int64(len(data)) ||
		r.Text != "77: line 00007\n13574: line 01234\n54989: line 04999\n" {
		t.Fatalf("%+v", r)
	}
	// A small max_bytes stops after the first match; next_offset resumes at the next one.
	r = p.GrepLog("j", re, 0, 10)
	if r.Matches != 1 || !r.More || r.Next != 13574 {
		t.Fatalf("%+v", r)
	}
	if r = p.GrepLog("j", re, r.Next, 1<<20); r.Matches != 2 || r.More {
		t.Fatalf("%+v", r)
	}
	if r = p.GrepLog("j", regexp.MustCompile("nope"), 0, 1<<20); r.Matches != 0 || r.Text != "" {
		t.Fatalf("%+v", r)
	}
}

func TestGrepLogAcrossTheDroppedMiddle(t *testing.T) {
	p := newJob(t)
	w, err := OpenLog(p, "j", 4000)
	if err != nil {
		t.Fatal(err)
	}
	data := stream(2000)
	writeChunks(t, w, data)
	w.Close()
	r := p.GrepLog("j", regexp.MustCompile(`^line 00000$|dropped|line 01999`), 0, 1<<20)
	lines := strings.Split(strings.TrimSuffix(r.Text, "\n"), "\n")
	if r.Matches != 3 || len(lines) != 3 || lines[0] != "0: line 00000" || !strings.Contains(lines[1], "bytes of output dropped") ||
		lines[2] != fmt.Sprintf("%d: line 01999", len(data)-11) {
		t.Fatalf("%+v", r)
	}
}

// A copy follows a log that is still rotating. Whatever the timing, a dropped range must come back as a gap: the
// reader's marker line in the copy would be taken for output and shift every offset after it.
func TestReadLogChunkNeverCopiesTheMarker(t *testing.T) {
	p := newJob(t)
	w, err := OpenLog(p, "j", 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		line := bytes.Repeat([]byte("x"), 63)
		line = append(line, '\n')
		for i := 0; i < 40000; i++ {
			if _, err := w.Write(line); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	var off int64
	for {
		data, next, gap, err := p.ReadLogChunk("j", off, 512)
		if errors.Is(err, fs.ErrNotExist) {
			continue // rotated away on every retry: the node's sync tries again the same way
		}
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("[daleq]")) {
			t.Fatalf("the marker came back as output at %d: %q", off, data)
		}
		if !gap && next != off+int64(len(data)) {
			t.Fatalf("read %d bytes at %d but next is %d", len(data), off, next)
		}
		off = next
		select {
		case <-done:
			if next >= p.LogSize("j") {
				return
			}
		default:
		}
	}
}

func TestTailLinesAreBounded(t *testing.T) {
	p := newJob(t)
	w, err := OpenLog(p, "j", 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("first\n" + strings.Repeat("é", 100*1024) + "\nlast\n"))
	w.Close()
	got := strings.Split(p.TailLines("j", 30), "\n")
	if len(got) != 3 || got[0] != "first" || got[2] != "last" || len(got[1]) > TailLineMax+len("…") ||
		!strings.HasSuffix(got[1], "…") || !utf8.ValidString(got[1]) {
		t.Fatalf("%d lines, the long one %d bytes", len(got), len(got[1]))
	}
	p2 := newJob(t)
	w, _ = OpenLog(p2, "j", 0)
	for i := 0; i < 100; i++ {
		w.Write([]byte(strings.Repeat("x", 400) + "\n"))
	}
	w.Write([]byte("end\n"))
	w.Close()
	tail := p2.TailLines("j", 100)
	if len(tail) > TailMax || !strings.HasSuffix(tail, "\nend") {
		t.Fatalf("%d bytes", len(tail))
	}
}
