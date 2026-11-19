package store

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// clock is a writer's clock that tests move by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// base is a whole second, so "half a second later" stays in the same one.
var base = time.Unix(1_800_000_000, 0)

// timedLog opens job j's log with a clock at base.
func timedLog(t *testing.T, p Paths, capBytes int64) (*LogWriter, *clock) {
	t.Helper()
	w, err := OpenLog(p, "j", capBytes)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{base}
	w.now = c.now
	return w, c
}

// open is the side of a window that has no limit.
const open = -1 << 20

// window reads the lines of the window [since, until], given in seconds after base.
func window(t *testing.T, p Paths, since, until float64) string {
	t.Helper()
	at := func(sec float64) time.Time {
		if sec == open {
			return time.Time{}
		}
		return base.Add(time.Duration(sec * float64(time.Second)))
	}
	size := p.LogSize("j")
	stamps, ok := p.LogStamps("j")
	if !ok {
		t.Fatal("no index")
	}
	from, to := p.WindowRange("j", stamps, at(since), at(until), size)
	return string(p.readRange("j", from, to))
}

func TestIndexHasOneEntryPerSecondOfOutput(t *testing.T) {
	p := newJob(t)
	w, c := timedLog(t, p, 0)
	fmt.Fprint(w, "a\n") // second 0
	c.t = base.Add(400 * time.Millisecond)
	fmt.Fprint(w, "b\n") // still second 0: no entry
	c.t = base.Add(time.Second)
	fmt.Fprint(w, "c\n")
	c.t = base.Add(time.Hour) // an hour of silence adds nothing
	fmt.Fprint(w, "d\n")
	c.t = base.Add(time.Hour - time.Minute) // the clock went back: counted at the last entry's time
	fmt.Fprint(w, "e\n")
	w.Close()
	stamps, ok := p.LogStamps("j")
	want := []LogStamp{{0, base.Unix(), 1}, {4, base.Unix() + 1, 1}, {6, base.Unix() + 3600, 1}}
	if !ok || fmt.Sprint(stamps) != fmt.Sprint(want) {
		t.Fatalf("%v %v, want %v", ok, stamps, want)
	}
	if first, last := LogSpan(stamps); !first.Equal(base) || !last.Equal(base.Add(time.Hour)) {
		t.Fatalf("%s %s", first, last)
	}
	if s := StampAt(stamps, 5); s != want[1] {
		t.Fatalf("%v", s)
	}
}

// A job that prints every second for days must not grow its index without end: the step doubles per band.
func TestIndexStaysSmallOnLongJobs(t *testing.T) {
	p := newJob(t)
	w, c := timedLog(t, p, 0)
	const seconds = stampBand*3 + 1000 // band 0 lasts stampBand seconds, band 1 twice that
	for i := 0; i < seconds; i++ {
		c.t = base.Add(time.Duration(i) * time.Second)
		if _, err := w.Write([]byte("x\n")); err != nil {
			t.Fatal(err)
		}
	}
	w.Close()
	stamps, ok := p.LogStamps("j")
	if !ok || len(stamps) < 2*stampBand || len(stamps) > 2*stampBand+300 {
		t.Fatalf("%v: %d entries for %d seconds", ok, len(stamps), seconds)
	}
	if a, b, c := stamps[0], stamps[stampBand+5], stamps[len(stamps)-1]; a.Width != 1 || b.Width != 2 || c.Width != 4 || b.Sec%2 != 0 || c.Sec%4 != 0 {
		t.Fatalf("%v %v %v", a, b, c)
	}
	if fi, err := os.Stat(p.LogIndex("j")); err != nil || fi.Size() > 1<<20 {
		t.Fatalf("index is %d bytes: %v", fi.Size(), err)
	}
	// A coarse entry covers its whole step: second 40000 falls in a 2-second entry and comes back with its pair.
	if got := window(t, p, 40000, 40000); got != "x\nx\n" {
		t.Fatalf("%.100q", got)
	}
}

func TestIndexContinuesWhenTheLogIsReopened(t *testing.T) {
	p := newJob(t)
	w, c := timedLog(t, p, 0)
	fmt.Fprint(w, "note\n")
	w.Close()
	// A crash cut the index in the middle of a line: the next entry starts on a line of its own.
	f, _ := os.OpenFile(p.LogIndex("j"), os.O_WRONLY|os.O_APPEND, 0o600)
	fmt.Fprint(f, "5 18")
	f.Close()
	w, _ = timedLog(t, p, 0)
	fmt.Fprint(w, "same second\n") // no second entry for it
	c2 := &clock{c.t.Add(3 * time.Second)}
	w.now = c2.now
	fmt.Fprint(w, "later\n")
	w.Close()
	stamps, ok := p.LogStamps("j")
	if want := []LogStamp{{0, base.Unix(), 1}, {17, base.Unix() + 3, 1}}; !ok || fmt.Sprint(stamps) != fmt.Sprint(want) {
		t.Fatalf("%v %v", ok, stamps)
	}
}

// Output written by a daleq without the index: writing more to it starts no index, and nothing dates it.
func TestLogWithoutAnIndexStaysWithoutOne(t *testing.T) {
	p := newJob(t)
	if err := os.WriteFile(p.Log("j"), []byte("old output\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, _ := timedLog(t, p, 0)
	fmt.Fprint(w, "new output\n")
	w.Close()
	if _, err := os.Stat(p.LogIndex("j")); err == nil {
		t.Fatal("an index that starts in the middle of the output")
	}
	if stamps, ok := p.LogStamps("j"); ok {
		t.Fatalf("%v", stamps)
	}
	if got, _ := readAll(t, p, 0); got != "old output\nnew output\n" {
		t.Fatalf("%q", got)
	}
}

func TestWindowEdges(t *testing.T) {
	p := newJob(t)
	w, c := timedLog(t, p, 0)
	for _, sec := range []int{0, 1, 2, 10, 11} { // silence from second 3 to 9
		c.t = base.Add(time.Duration(sec)*time.Second + 300*time.Millisecond)
		fmt.Fprintf(w, "at %d\n", sec)
	}
	w.Close()
	for _, tc := range []struct {
		since, until float64
		want         string
	}{
		{open, open, "at 0\nat 1\nat 2\nat 10\nat 11\n"},
		{1, 2, "at 1\nat 2\n"},     // both ends count
		{1.9, 2.1, "at 1\nat 2\n"}, // an end inside a second takes the whole second
		{2, open, "at 2\nat 10\nat 11\n"},
		{open, 1, "at 0\nat 1\n"},
		{open, 0, "at 0\n"},
		{3, 9, ""}, // the silence: nothing, not the lines next to it
		{3, 10, "at 10\n"},
		{2.5, 9.9, "at 2\n"},
		{11, 11, "at 11\n"},
		{12, open, ""},   // after the last output
		{open, -0.5, ""}, // before the first
		{50, 60, ""},
	} {
		if got := window(t, p, tc.since, tc.until); got != tc.want {
			t.Errorf("since %v until %v: %q, want %q", tc.since, tc.until, got, tc.want)
		}
	}
}

// Output arrives in pieces that do not end with a line. A line is in the window when any part of it was written
// then, and it is always returned whole.
func TestWindowKeepsLinesWhole(t *testing.T) {
	p := newJob(t)
	w, c := timedLog(t, p, 0)
	write := func(sec int, s string) {
		c.t = base.Add(time.Duration(sec) * time.Second)
		fmt.Fprint(w, s)
	}
	write(0, "first\nsec")
	write(5, "ond half\nthird\nfou")
	write(9, "rth\nfifth\n")
	write(20, "no newline at the end")
	w.Close()
	for _, tc := range []struct {
		since, until float64
		want         string
	}{
		{0, 0, "first\nsecond half\n"},
		{5, 5, "second half\nthird\nfourth\n"},
		{9, 9, "fourth\nfifth\n"},
		{6, 8, ""},
		{20, open, "no newline at the end"},
		{9, open, "fourth\nfifth\nno newline at the end"},
	} {
		if got := window(t, p, tc.since, tc.until); got != tc.want {
			t.Errorf("since %v until %v: %q, want %q", tc.since, tc.until, got, tc.want)
		}
	}
}

// Under the log cap the index keeps logical offsets: a window in the kept tail reads its lines, and one that
// reaches into the dropped middle shows the marker, never lines from another time.
func TestWindowOnACappedLog(t *testing.T) {
	p := newJob(t)
	w, c := timedLog(t, p, 4000) // head 2000 bytes, segments of 1000
	for i := 0; i < 2000; i++ {  // 11 bytes a line, 10 lines a second
		c.t = base.Add(time.Duration(i/10) * time.Second)
		fmt.Fprintf(w, "line %05d\n", i)
	}
	w.Close()
	if p.LogDropped("j") == 0 {
		t.Fatal("nothing dropped")
	}
	if got := window(t, p, 199, 199); got != string(stream(2000)[1990*11:]) {
		t.Fatalf("tail: %q", got)
	}
	if got := window(t, p, 3, 3); got != string(stream(40)[30*11:]) {
		t.Fatalf("head: %q", got)
	}
	got := window(t, p, 100, 101) // long gone
	if !strings.Contains(got, "bytes of output dropped") || strings.Contains(got, "line 0") {
		t.Fatalf("dropped: %q", got)
	}
	// From the head into the dropped part: the head's lines, then the marker.
	got = window(t, p, 17, 30)
	if !strings.HasPrefix(got, "line 00170\n") || !strings.Contains(got, "bytes of output dropped") || strings.Count(got, "line ") > 20 {
		t.Fatalf("across: %q", got)
	}
}

func TestTailLinesInARange(t *testing.T) {
	p := newJob(t)
	w, _ := timedLog(t, p, 0)
	w.Write(stream(100))
	w.Close()
	if got := p.TailLinesIn("j", 2, 110, 550); got != "line 00048\nline 00049" {
		t.Fatalf("%q", got)
	}
	if got := p.TailLinesIn("j", 50, 110, 143); got != "line 00010\nline 00011\nline 00012" {
		t.Fatalf("%q", got)
	}
	if got := p.TailLinesIn("j", 5, 220, 220); got != "" {
		t.Fatalf("%q", got)
	}
}

// A mirror copies the source's times; it never dates output by its own clock.
func TestMirrorTakesItsTimesFromTheSource(t *testing.T) {
	p := newJob(t)
	w, err := OpenMirror(p, "j", 0)
	if err != nil {
		t.Fatal(err)
	}
	var stamps []LogStamp
	src := []LogStamp{{0, 500, 1}, {6, 507, 1}, {19, 600, 2}}
	SplitByStamps(src, 0, []byte("first\nsecond\nthird\nfourth\n"), func(off int64, part []byte, at LogStamp) {
		stamps = append(stamps, at)
		if off != w.Size() {
			t.Fatalf("part at %d, mirror at %d", off, w.Size())
		}
		w.Stamp(at.Sec, at.Width)
		w.Write(part[:len(part)/2]) // a piece cut by a sync: the rest comes with the same stamp
		w.Stamp(at.Sec, at.Width)
		w.Write(part[len(part)/2:])
	})
	w.Close()
	if got, ok := p.LogStamps("j"); !ok || fmt.Sprint(got) != fmt.Sprint(src) || fmt.Sprint(stamps) != fmt.Sprint(src) {
		t.Fatalf("%v %v (parts %v)", ok, got, stamps)
	}
	// A part that starts inside an entry belongs to it.
	SplitByStamps(src, 8, []byte("cond\nthird\nfo"), func(off int64, part []byte, at LogStamp) {
		if want := map[int64]string{8: "cond\nthird\n@507", 19: "fo@600"}; want[off] != fmt.Sprintf("%s@%d", part, at.Sec) {
			t.Fatalf("%d: %q at %v", off, part, at)
		}
	})

	// A node that sends no times (an older daleq): the mirror has no index. One that stops sending them makes the
	// index unusable, since the rest of the output cannot be dated.
	for name, times := range map[string][]int64{"never": {0, 0}, "stopped": {500, 0}, "late": {0, 500}} {
		p := newJob(t)
		w, _ := OpenMirror(p, "j", 0)
		for _, sec := range times {
			w.Stamp(sec, 1)
			w.Write([]byte("output\n"))
		}
		w.Close()
		if got, ok := p.LogStamps("j"); ok {
			t.Fatalf("%s: %v", name, got)
		}
	}
}

func grepLines(r GrepResult) []string {
	return strings.Split(strings.TrimSuffix(r.Text, "\n"), "\n")
}

func TestGrepContextMergesGroupsThatTouch(t *testing.T) {
	p := newJob(t)
	w, _ := timedLog(t, p, 0)
	w.Write(stream(100))
	w.Close()
	// 10 and 13 overlap (C=2), 17 touches 13's context end to end, 40 stands alone, 99 has no line after it, and 0
	// none before.
	re := regexp.MustCompile(`line 000(00|10|13|18|40|99)$`)
	r := p.GrepLogIn("j", re, 0, 1<<20, GrepOptions{Before: 2, After: 2})
	want := []string{
		"0: line 00000", "11- line 00001", "22- line 00002",
		"--",
		"88- line 00008", "99- line 00009", "110: line 00010", "121- line 00011", "132- line 00012", "143: line 00013",
		"154- line 00014", "165- line 00015", "176- line 00016", "187- line 00017", "198: line 00018", "209- line 00019", "220- line 00020",
		"--",
		"418- line 00038", "429- line 00039", "440: line 00040", "451- line 00041", "462- line 00042",
		"--",
		"1067- line 00097", "1078- line 00098", "1089: line 00099",
	}
	if got := grepLines(r); r.Matches != 6 || r.More || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%d matches, more %v:\n%s", r.Matches, r.More, r.Text)
	}
	// Before and after are counted apart.
	r = p.GrepLogIn("j", regexp.MustCompile(`line 000(10|12)$`), 0, 1<<20, GrepOptions{Before: 1})
	if want := "99- line 00009\n110: line 00010\n121- line 00011\n132: line 00012\n"; r.Text != want {
		t.Fatalf("%q", r.Text)
	}
	r = p.GrepLogIn("j", regexp.MustCompile(`line 000(10|13)$`), 0, 1<<20, GrepOptions{After: 1})
	if want := "110: line 00010\n121- line 00011\n--\n143: line 00013\n154- line 00014\n"; r.Text != want {
		t.Fatalf("%q", r.Text)
	}
	// Without context nothing changes: no separators.
	if r = p.GrepLog("j", regexp.MustCompile(`line 000(10|40)$`), 0, 1<<20); r.Text != "110: line 00010\n440: line 00040\n" {
		t.Fatalf("%q", r.Text)
	}
	// The scan stops at End: neither matches nor context from beyond it.
	r = p.GrepLogIn("j", re, 0, 1<<20, GrepOptions{Before: 2, After: 2, End: 132})
	if got := grepLines(r); r.Matches != 2 || got[len(got)-1] != "121- line 00011" || r.Next != 132 {
		t.Fatalf("%+v", r)
	}
}

// Context counts towards max_bytes like matches do, and following next_offset still finds every match once.
func TestGrepContextKeepsTheCap(t *testing.T) {
	p := newJob(t)
	w, _ := timedLog(t, p, 0)
	w.Write(stream(3000))
	w.Close()
	re := regexp.MustCompile(`line 0\d\d\d7$`) // every tenth line
	for _, maxBytes := range []int64{60, 100, 333, 1000, 16 * 1024} {
		var matches []string
		pages := 0
		for off := int64(0); ; pages++ {
			r := p.GrepLogIn("j", re, off, maxBytes, GrepOptions{Before: 3, After: 2})
			if int64(len(r.Text)) > maxBytes {
				t.Fatalf("max %d: %d bytes", maxBytes, len(r.Text))
			}
			for _, l := range grepLines(r) {
				if strings.Contains(l, ": ") {
					matches = append(matches, l)
				}
			}
			if !r.More {
				break
			}
			if r.Next <= off || r.Matches == 0 || pages > 1000 {
				t.Fatalf("max %d: stuck at %d: %+v", maxBytes, off, r)
			}
			off = r.Next
		}
		if len(matches) != 300 || matches[0] != "77: line 00007" || matches[299] != "32967: line 02997" {
			t.Fatalf("max %d: %d matches in %d pages", maxBytes, len(matches), pages)
		}
	}
	// The first match is shown even when its leading context does not fit: the nearest lines are kept.
	r := p.GrepLogIn("j", re, 0, 40, GrepOptions{Before: 3, After: 2})
	if r.Text != "66- line 00006\n77: line 00007\n" || !r.More {
		t.Fatalf("%+v", r)
	}
	// A match that does not fit after others is left for the next call, which starts at its leading context.
	r = p.GrepLogIn("j", re, 0, 120, GrepOptions{Before: 3, After: 2})
	if r.Matches != 1 || !r.More || r.Next != 14*11 {
		t.Fatalf("%+v", r)
	}
	if r = p.GrepLogIn("j", re, r.Next, 120, GrepOptions{Before: 3, After: 2}); !strings.HasPrefix(r.Text, "154- line 00014\n165- line 00015\n176- line 00016\n187: line 00017\n") {
		t.Fatalf("%+v", r)
	}
	// Long context lines are cut like matches.
	p = newJob(t)
	w, _ = timedLog(t, p, 0)
	fmt.Fprintf(w, "%s\nhit\n%s\n", strings.Repeat("a", 5000), strings.Repeat("b", 5000))
	w.Close()
	r = p.GrepLogIn("j", regexp.MustCompile("^hit$"), 0, 16*1024, GrepOptions{Before: 1, After: 1})
	if lines := grepLines(r); len(lines) != 3 || len(lines[0]) > 520 || len(lines[2]) > 520 || !strings.HasSuffix(lines[2], "…") {
		t.Fatalf("%d bytes: %.80q", len(r.Text), r.Text)
	}
}

func TestGrepContextAcrossTheDroppedMiddle(t *testing.T) {
	p := newJob(t)
	w, _ := timedLog(t, p, 4000)
	w.Write(stream(2000))
	w.Close()
	// The last line of the head and the first after the gap: the marker stands between them as context.
	headLast := fileSize(p.Log("j"))/11 - 1
	r := p.GrepLogIn("j", regexp.MustCompile(fmt.Sprintf(`^line %05d$`, headLast)), 0, 1<<20, GrepOptions{After: 3})
	lines := grepLines(r)
	if r.Matches != 1 || len(lines) != 4 || !strings.Contains(lines[2], "bytes of output dropped") || !strings.Contains(lines[2], "- ") {
		t.Fatalf("%q", r.Text)
	}
}
