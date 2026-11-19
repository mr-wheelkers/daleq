//go:build !windows

package server

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/store"
)

func TestParseWhen(t *testing.T) {
	zone := time.FixedZone("test", 2*3600)
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04:05", s, zone)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	started, finished := at("2026-11-18 23:50:20").UTC(), at("2026-11-19 00:20:00").UTC()
	ran := &model.Job{ID: "ran", SubmittedAt: started.Add(-time.Minute), StartedAt: &started, FinishedAt: &finished}
	running := &model.Job{ID: "running", SubmittedAt: started, StartedAt: &started}
	queued := &model.Job{ID: "queued", SubmittedAt: started}
	now := at("2026-11-19 10:00:00").Add(700 * time.Millisecond)
	for _, tc := range []struct {
		in   string
		job  *model.Job
		want string // "" = the zero time, "error…" = an error containing the rest
	}{
		{"", ran, ""},
		{"2m", ran, "2026-11-19 09:58:00"},
		{"-2m", ran, "2026-11-19 09:58:00"},
		{" 1h30m ", ran, "2026-11-19 08:30:00"},
		{"90s", ran, "2026-11-19 09:58:30"},
		{"0s", ran, "2026-11-19 10:00:00"},
		{"+90s", ran, "2026-11-18 23:51:50"},
		{"+0s", ran, "2026-11-18 23:50:20"},
		{"+1m", queued, "error:has not started"},
		// A time of day is one while the job ran: before midnight on the day it started, after it on the next.
		{"23:55", ran, "2026-11-18 23:55:00"},
		{"00:05:30", ran, "2026-11-19 00:05:30"},
		{"23:50", ran, "2026-11-18 23:50:00"}, // the minute it started in
		// Outside the run: the one nearest to it, so "until 00:30" ends after the job, not a day before it.
		{"00:30", ran, "2026-11-19 00:30:00"},
		{"23:00", ran, "2026-11-18 23:00:00"},
		// A job that still runs: the latest one up to now.
		{"09:15", running, "2026-11-19 09:15:00"},
		{"23:55", running, "2026-11-18 23:55:00"},
		{"2026-11-19T00:01:02Z", ran, "2026-11-19 02:01:02"},
		{"2026-11-19T00:01:02.75+02:00", ran, "2026-11-19 00:01:02"},
		{"2026-11-19 00:01:02", ran, "2026-11-19 00:01:02"}, // no zone: the daemon's
		{"2026-11-19T00:01", ran, "2026-11-19 00:01:00"},
		{"yesterday", ran, "error:cannot read \"yesterday\""},
		{"120", ran, "error:how long ago"},
		{"+soon", ran, "error:cannot read"},
		{"--2m", ran, "error:cannot read"},
		{"25:00", ran, "error:cannot read"},
	} {
		got, err := parseWhen("since", tc.in, now, tc.job)
		switch {
		case strings.HasPrefix(tc.want, "error:"):
			if err == nil || !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), strings.TrimPrefix(tc.want, "error:")) {
				t.Errorf("%q: %v, %v", tc.in, got, err)
			}
		case err != nil:
			t.Errorf("%q: %v", tc.in, err)
		case tc.want == "":
			if !got.IsZero() {
				t.Errorf("%q: %v", tc.in, got)
			}
		case !got.Equal(at(tc.want)):
			t.Errorf("%q: %s, want %s", tc.in, got.In(zone).Format("2006-01-02 15:04:05"), tc.want)
		}
	}
}

// timedJob is a finished job whose output and time index are written by hand: "at N" lines, lines[i] of them in
// second i after the returned time.
func timedJob(t *testing.T, d *Daemon, lines ...int) (string, time.Time) {
	t.Helper()
	v, _ := d.Submit(req(t, "true"))
	waitDone(t, d, v.ID)
	base := time.Unix(time.Now().Unix()-3600, 0)
	var log, idx strings.Builder
	for sec, n := range lines {
		if n > 0 {
			fmt.Fprintf(&idx, "%d %d\n", log.Len(), base.Unix()+int64(sec))
		}
		for i := 0; i < n; i++ {
			fmt.Fprintf(&log, "at %03d line %03d\n", sec, i) // 16 bytes
		}
	}
	if err := os.WriteFile(d.Paths.Log(v.ID), []byte(log.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.Paths.LogIndex(v.ID), []byte(idx.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return v.ID, base
}

func rfc(t time.Time) string { return t.Format(time.RFC3339) }

func TestLogsInATimeWindow(t *testing.T) {
	d := newDaemon(t, Config{})
	id, base := timedJob(t, d, 3, 0, 0, 2, 4) // seconds 0, 3 and 4; silence between
	sec := func(n int) string { return rfc(base.Add(time.Duration(n) * time.Second)) }

	c, err := d.LogsIn(id, 0, 0, 0, LogOptions{Since: sec(3), Until: sec(3)})
	if err != nil || c.Text != "at 003 line 000\nat 003 line 001\n" || c.Offset != 48 || c.NextOffset != 80 || !c.EOF || c.Size != 144 {
		t.Fatalf("%v %+v", err, c)
	}
	if w := c.Window; w == nil || w.From != 48 || w.To != 80 || w.Since != sec(3) || w.Until != sec(3) || w.FirstOutput != sec(0) || w.LastOutput != sec(4) {
		t.Fatalf("%+v", c.Window)
	}
	// The silence holds nothing; the answer still says when there was output.
	c, err = d.LogsIn(id, 0, 0, 0, LogOptions{Since: sec(1), Until: sec(2)})
	if err != nil || c.Text != "" || !c.EOF || c.Window.From != c.Window.To || c.Window.LastOutput != sec(4) {
		t.Fatalf("%v %+v %+v", err, c, c.Window)
	}
	// One side only, and how long ago: the job's output is an hour old.
	if c, _ = d.LogsIn(id, 0, 0, 0, LogOptions{Since: sec(4)}); c.Text != "at 004 line 000\nat 004 line 001\nat 004 line 002\nat 004 line 003\n" || !c.EOF {
		t.Fatalf("%+v", c)
	}
	if c, _ = d.LogsIn(id, 0, 0, 0, LogOptions{Until: sec(0)}); c.Text != "at 000 line 000\nat 000 line 001\nat 000 line 002\n" || !c.EOF {
		t.Fatalf("%+v", c)
	}
	if c, _ = d.LogsIn(id, 0, 0, 0, LogOptions{Since: "30m"}); c.Text != "" || c.Window.From != 144 {
		t.Fatalf("%+v", c)
	}
	if c, _ = d.LogsIn(id, 0, 0, 0, LogOptions{Since: "2h", Until: "30m"}); len(c.Text) != 144 || !c.EOF {
		t.Fatalf("%+v", c)
	}
	// max_bytes still bounds a read, and next_offset walks the window to its end and no further.
	var got string
	for off, calls := int64(0), 0; ; calls++ {
		c, err := d.LogsIn(id, off, 50, 0, LogOptions{Since: sec(3)})
		if err != nil || len(c.Text) > 50 || calls > 10 {
			t.Fatalf("%v %+v", err, c)
		}
		got += c.Text
		if off = c.NextOffset; c.EOF {
			break
		}
	}
	if len(got) != 96 || !strings.HasPrefix(got, "at 003 line 000\n") {
		t.Fatalf("%q", got)
	}
	// An offset outside the window is moved into it.
	if c, _ = d.LogsIn(id, 130, 0, 0, LogOptions{Until: sec(3)}); c.Text != "" || c.Offset != 80 || c.NextOffset != 80 || !c.EOF {
		t.Fatalf("%+v", c)
	}
	// The tail of a window.
	c, _ = d.LogsIn(id, 0, 0, 2, LogOptions{Until: sec(3)})
	if c.Text != "at 003 line 000\nat 003 line 001" || c.NextOffset != 80 || c.Window == nil {
		t.Fatalf("%+v", c)
	}
	// grep in a window, with context that stays inside it.
	g, err := d.GrepLogsIn(id, "line 000", 0, 0, LogOptions{Since: sec(3), Before: 1, After: 1})
	want := "48: at 003 line 000\n64- at 003 line 001\n80: at 004 line 000\n96- at 004 line 001\n"
	if err != nil || g.Text != want || g.Matches != 2 || g.Window.From != 48 || g.Before != 1 || g.After != 1 || g.Offset != 48 || g.NextOffset != 144 {
		t.Fatalf("%v %+v", err, g)
	}
	if g, _ = d.GrepLogsIn(id, "line 000", 0, 0, LogOptions{Until: sec(3), Before: 1}); g.Text != "0: at 000 line 000\n--\n32- at 000 line 002\n48: at 003 line 000\n" {
		t.Fatalf("%q", g.Text)
	}
	if g, _ = d.GrepLogsIn(id, "line", 0, 0, LogOptions{Since: sec(1), Until: sec(2)}); g.Text != "" || g.Matches != 0 || g.More {
		t.Fatalf("%+v", g)
	}

	for what, o := range map[string]LogOptions{
		"since (":              {Since: sec(4), Until: sec(3)},
		"cannot read \"soon\"": {Since: "soon"},
		"until: cannot read":   {Until: "12:99"},
		"pass grep too":        {Before: 2},
	} {
		if _, err := d.LogsIn(id, 0, 0, 0, o); !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), what) {
			t.Errorf("%+v: %v", o, err)
		}
	}
	for _, o := range []LogOptions{{Before: MaxContext + 1}, {After: -1}} {
		if _, err := d.GrepLogsIn(id, "x", 0, 0, o); !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "context is 0 to 100") {
			t.Errorf("%+v: %v", o, err)
		}
	}
	// Over the socket: the same options, and the same kind of error.
	res := d.Handle(Request{Op: OpLogs, Ref: id, Grep: "line 001", CtxBefore: 1, Since: sec(4)})
	if !res.OK || res.Grep == nil || res.Grep.Text != "80- at 004 line 000\n96: at 004 line 001\n" || res.Grep.Window == nil {
		t.Fatalf("%+v %+v", res, res.Grep)
	}
	if res = d.Handle(Request{Op: OpLogs, Ref: id, Since: sec(3), TailLines: 1}); !res.OK || res.Logs.Text != "at 004 line 003" {
		t.Fatalf("%+v %+v", res, res.Logs)
	}
	if res = d.Handle(Request{Op: OpLogs, Ref: id, CtxAfter: 1}); res.OK || res.Code != "bad_request" {
		t.Fatalf("%+v", res)
	}
}

// A job run by a daleq without the index: a window on it is refused with the reason, and everything else reads it
// as before.
func TestTimeWindowOnAJobWithoutTimes(t *testing.T) {
	d := newDaemon(t, Config{})
	id, _ := timedJob(t, d, 2, 2)
	if err := os.Remove(d.Paths.LogIndex(id)); err != nil {
		t.Fatal(err)
	}
	for _, o := range []LogOptions{{Since: "2h"}, {Until: "1m"}, {Since: "+0s", Until: "0s"}} {
		_, err := d.LogsIn(id, 0, 0, 0, o)
		if !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "has no times") || !strings.Contains(err.Error(), "by offset, tail or grep") {
			t.Fatalf("%+v: %v", o, err)
		}
		if _, err = d.GrepLogsIn(id, "line", 0, 0, o); !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "has no times") {
			t.Fatalf("grep %+v: %v", o, err)
		}
		if _, err = d.LogsIn(id, 0, 0, 5, o); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("tail %+v: %v", o, err)
		}
	}
	if res := d.Handle(Request{Op: OpLogs, Ref: id, Since: "5m"}); res.OK || res.Code != "bad_request" || !strings.Contains(res.Error, "has no times") {
		t.Fatalf("%+v", res)
	}
	if c, err := d.Logs(id, 0, 0, 0); err != nil || len(c.Text) != 64 || c.Window != nil {
		t.Fatalf("%v %+v", err, c)
	}
	if g, err := d.GrepLogsIn(id, "at 001 line 000", 0, 0, LogOptions{Before: 1, After: 1}); err != nil || g.Text != "16- at 000 line 001\n32: at 001 line 000\n48- at 001 line 001\n" {
		t.Fatalf("%v %+v", err, g)
	}
	// An index that does not cover the start of the output dates nothing either.
	if err := os.WriteFile(d.Paths.LogIndex(id), []byte(fmt.Sprintf("32 %d\n", time.Now().Unix())), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LogsIn(id, 0, 0, 0, LogOptions{Since: "2h"}); !errors.Is(err, ErrBadRequest) {
		t.Fatal(err)
	}
	// No output at all is not an old job: the window is empty.
	v, _ := d.Submit(req(t, "true"))
	waitDone(t, d, v.ID)
	if c, err := d.LogsIn(v.ID, 0, 0, 0, LogOptions{Since: "5m"}); err != nil || c.Text != "" || c.Window == nil {
		t.Fatalf("%v %+v", err, c)
	}
}

// The real thing: the supervisor dates the output as it arrives.
func TestSupervisorDatesTheOutput(t *testing.T) {
	d := newDaemon(t, Config{})
	v, _ := d.Submit(req(t, "echo early; sleep 1.2; echo late"))
	waitDone(t, d, v.ID)
	stamps, ok := d.Paths.LogStamps(v.ID)
	if !ok || len(stamps) != 2 || stamps[1].Off != 6 || stamps[1].Sec <= stamps[0].Sec {
		t.Fatalf("%v %v", ok, stamps)
	}
	early, late := time.Unix(stamps[0].Sec, 0), time.Unix(stamps[1].Sec, 0)
	if c, err := d.LogsIn(v.ID, 0, 0, 0, LogOptions{Since: rfc(late)}); err != nil || c.Text != "late\n" {
		t.Fatalf("%v %+v", err, c)
	}
	if c, err := d.LogsIn(v.ID, 0, 0, 0, LogOptions{Until: rfc(early)}); err != nil || c.Text != "early\n" {
		t.Fatalf("%v %+v", err, c)
	}
	if c, err := d.LogsIn(v.ID, 0, 0, 0, LogOptions{Since: "+0s", Until: "0s"}); err != nil || c.Text != "early\nlate\n" {
		t.Fatalf("%v %+v", err, c)
	}
	// A running job: a window that is still open is not at its end.
	r, _ := d.Submit(req(t, "echo up; sleep 30"))
	for i := 0; d.Paths.LogSize(r.ID) == 0; i++ {
		if i > 400 {
			t.Fatal("no output")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c, err := d.LogsIn(r.ID, 0, 0, 0, LogOptions{Since: "1m"}); err != nil || c.Text != "up\n" || c.EOF {
		t.Fatalf("%v %+v", err, c)
	}
	if c, err := d.LogsIn(r.ID, 0, 0, 0, LogOptions{Until: "1h"}); err != nil || c.Text != "" || !c.EOF {
		t.Fatalf("%v %+v", err, c)
	}
}

// An own-home node's output is dated on the node, and the coordinator's copy gets the same times: not the times
// the pieces arrived, which a node that was out of reach for a while delivers all at once.
func TestOwnHomeNodeShipsTheTimesOfItsOutput(t *testing.T) {
	d, _ := coordinatorOnly(t, Config{MaxLogMB: 1})
	a := ownHomeNode(t, d, "far")
	v, _ := d.Submit(req(t, "echo early; sleep 1.2; echo late"))
	for i := 0; ; i++ { // until the node has taken the job and started it
		if _, err := os.Stat(a.Paths.Spec(v.ID)); err == nil {
			break
		}
		if i > 500 {
			t.Fatal("the node did not start the job")
		}
		a.SyncOnce()
		time.Sleep(10 * time.Millisecond)
	}
	// The node hears nothing from the coordinator until the job is over.
	for i := 0; ; i++ {
		if st, ok, _ := a.Paths.ReadStatus(v.ID); ok && st.State.Terminal() {
			break
		}
		if i > 1000 {
			t.Fatal("the job did not end on the node")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(1100 * time.Millisecond) // arrival is in a later second than any of the output
	stop := make(chan struct{})
	defer close(stop)
	go a.Run(stop)
	if v = waitDone(t, d, v.ID); v.State != model.Succeeded || v.Node != "far" {
		t.Fatalf("%s on %q: %s", v.State, v.Node, v.KillReason)
	}
	node, ok := a.Paths.LogStamps(v.ID)
	mirror, ok2 := d.Paths.LogStamps(v.ID)
	if !ok || !ok2 || len(node) < 2 || fmt.Sprint(node) != fmt.Sprint(mirror) {
		t.Fatalf("node %v %v, coordinator %v %v", ok, node, ok2, mirror)
	}
	late := time.Unix(node[len(node)-1].Sec, 0)
	if c, err := d.LogsIn(v.ID, 0, 0, 0, LogOptions{Since: rfc(late)}); err != nil || c.Text != "late\n" {
		t.Fatalf("%v %+v", err, c)
	}

	// Through the log cap: what the coordinator kept has the node's times, on both sides of the dropped middle.
	big, _ := d.Submit(req(t, `i=0; while [ $i -lt 4000 ]; do printf '%0799d\n' $i; i=$((i+1)); done; sleep 1.2; echo done`))
	if big = waitDone(t, d, big.ID); big.State != model.Succeeded || big.LogDropped == 0 {
		t.Fatalf("%s, %d dropped: %s", big.State, big.LogDropped, big.KillReason)
	}
	node, ok = a.Paths.LogStamps(big.ID)
	mirror, ok2 = d.Paths.LogStamps(big.ID)
	if !ok || !ok2 {
		t.Fatalf("node %v, coordinator %v", ok, ok2)
	}
	for _, off := range []int64{0, 799, big.LogSize - 6, big.LogSize - 1} {
		if n, m := store.StampAt(node, off), store.StampAt(mirror, off); n.Sec != m.Sec || n.Sec == 0 {
			t.Fatalf("offset %d: node %v, coordinator %v", off, n, m)
		}
	}
	last := time.Unix(mirror[len(mirror)-1].Sec, 0)
	if c, err := d.LogsIn(big.ID, 0, 0, 0, LogOptions{Since: rfc(last)}); err != nil || c.Text != "done\n" {
		t.Fatalf("%v %.200q", err, c.Text)
	}
}

// A node's own lines in a job's output (written before the supervisor starts) are dated too: the index must start
// with the output, or nothing after them could be dated.
func TestNodeNotesStartTheIndex(t *testing.T) {
	a := &NodeAgent{Paths: store.Paths{Root: t.TempDir()}}
	if err := os.MkdirAll(a.Paths.JobDir("j"), 0o700); err != nil {
		t.Fatal(err)
	}
	a.noteJob("j", "checking out %s", "abc")
	a.noteJob("j", "checked out")
	noted := a.Paths.LogSize("j")
	w, err := store.OpenLog(a.Paths, "j", 0) // the supervisor's writer
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(w, "output")
	w.Close()
	stamps, ok := a.Paths.LogStamps("j")
	if !ok || stamps[0].Off != 0 || stamps[len(stamps)-1].Off > noted {
		t.Fatalf("%v %v (notes end at %d)", ok, stamps, noted)
	}
	text, _, _ := a.Paths.ReadLog("j", 0, 0)
	if lines := strings.Split(string(text), "\n"); len(lines) != 4 || !strings.HasSuffix(lines[0], "checking out abc") || lines[2] != "output" {
		t.Fatalf("%q", text)
	}
}
