package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/mr-wheelkers/daleq/internal/client"
	"github.com/mr-wheelkers/daleq/internal/model"
	"github.com/mr-wheelkers/daleq/internal/plugin"
	"github.com/mr-wheelkers/daleq/internal/server"
	"github.com/mr-wheelkers/daleq/internal/voice"
)

// topSnapshot is everything one frame of `daleq top` shows.
type topSnapshot struct {
	Jobs  []model.View
	Pools map[string]server.Pool
	Nodes []server.NodeView
	Awake *model.AwakeStatus // the daemon's keep-awake state
	Err   error              // the daemon could not be reached; the frame says so
}

func fetchTop(cl client.Client, recent int) topSnapshot {
	var s topSnapshot
	res, err := cl.Call(server.Request{Op: server.OpList, Limit: recent})
	if err != nil {
		s.Err = err
		return s
	}
	s.Jobs = res.Jobs
	if res, err = cl.Call(server.Request{Op: server.OpPools}); err == nil {
		s.Pools = res.Pools
	}
	if res, err = cl.Call(server.Request{Op: server.OpNodes}); err == nil {
		s.Nodes = res.Nodes
	}
	if res, err = cl.Call(server.Request{Op: server.OpPing}); err == nil {
		s.Awake = res.Awake
	}
	return s
}

// topCmd is a live status panel: nodes, running and queued jobs, pools and recent outcomes, redrawn in place.
// On a non-terminal stdout, or with --once, it prints one frame and exits.
func topCmd(cl client.Client, args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("top", flag.ContinueOnError)
	once := fs.Bool("once", false, "print one frame and exit")
	every := fs.Float64("every", 1, "refresh interval in seconds")
	recent := fs.Int("recent", 5, "finished jobs to show")
	if _, err := parse(fs, args); err != nil {
		return 64, err
	}
	cl.AutoStart = false // watching must not start a daemon
	f, isFile := stdout.(*os.File)
	tty := isFile && isTerminal(f)
	style := topStyle{color: tty && os.Getenv("NO_COLOR") == ""}
	width := func() int {
		if tty {
			if w := termWidth(f); w > 0 {
				return w
			}
		}
		return 0 // no limit
	}

	if *once || !tty {
		s := fetchTop(cl, *recent)
		if s.Err != nil {
			return 4, s.Err
		}
		io.WriteString(stdout, renderTop(s, time.Now(), width(), style))
		return 0, nil
	}

	interval := time.Duration(*every * float64(time.Second))
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	io.WriteString(stdout, "\x1b[?1049h\x1b[?25l") // alternate screen, hide cursor
	defer io.WriteString(stdout, "\x1b[?25h\x1b[?1049l")
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		frame := renderTop(fetchTop(cl, *recent), time.Now(), width(), style)
		// Home, then each line clears its own rest, then clear below: no flicker from a full clear.
		io.WriteString(stdout, "\x1b[H"+strings.ReplaceAll(frame, "\n", "\x1b[K\n")+"\x1b[J")
		select {
		case <-sigs:
			return 0, nil
		case <-tick.C:
		}
	}
}

type topStyle struct{ color bool }

func (st topStyle) paint(code, s string) string {
	if !st.color || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}
func (st topStyle) bold(s string) string { return st.paint("1", s) }
func (st topStyle) dim(s string) string  { return st.paint("2", s) }

func (st topStyle) state(s model.State, text string) string {
	switch s {
	case model.Succeeded:
		return st.paint("32", text)
	case model.Running, model.Ready:
		return st.paint("36", text)
	case model.Queued:
		return st.paint("33", text)
	case model.Cancelled:
		return st.dim(text)
	}
	return st.paint("31", text) // failed, timed out, orphaned...
}

// jobName is what a person recognises a job by: its label, else the plugin, else the command.
func jobName(v model.View) string {
	if v.Request.Label != "" {
		return v.Request.Label
	}
	if v.Request.Plugin != "" {
		return v.Request.Plugin + " " + string(v.Request.Args)
	}
	return v.Request.Cmd
}

func ago(now, t time.Time) string {
	d := now.Sub(t)
	if d < time.Second {
		return "now"
	}
	return compactDur(d) + " ago"
}

// compactDur prints 4s, 3m12s, 2h05m.
func compactDur(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

// renderTop draws one frame. width 0 means no truncation.
func renderTop(s topSnapshot, now time.Time, width int, st topStyle) string {
	var lines []string
	add := func(format string, a ...any) { lines = append(lines, fmt.Sprintf(format, a...)) }

	if s.Err != nil {
		add("%s  %s", st.bold("daleq top"), now.Format("15:04:05"))
		add("")
		add("%s %v", st.paint("31", "daemon unreachable:"), s.Err)
		add(st.dim("retrying; any daleq command starts the daemon"))
		return fitLines(lines, width)
	}

	var running, queued, done []model.View
	for _, v := range s.Jobs {
		switch {
		case v.State == model.Queued:
			queued = append(queued, v)
		case v.State.Active():
			running = append(running, v)
		default:
			done = append(done, v)
		}
	}
	sort.SliceStable(queued, func(a, b int) bool { return pos(queued[a]) < pos(queued[b]) })
	sort.SliceStable(done, func(a, b int) bool { return finished(done[a]).After(finished(done[b])) })

	add("%s   running %d   queued %d   nodes %d%s   %s", st.bold("daleq"), len(running), len(queued),
		len(s.Nodes), lostNote(s.Nodes, st), st.dim(now.Format("15:04:05")))
	if line := awakeLine(s.Awake, now); line != "" {
		add("%s", st.dim(line))
	}

	// The node column is only worth its width when there is more than one node to tell apart.
	idWidth := 0
	for _, n := range s.Nodes {
		idWidth = max(idWidth, min(utf8.RuneCountInString(n.ID), 24))
	}
	nodeCol := func(id string) string {
		if len(s.Nodes) <= 1 {
			return ""
		}
		return padRight(short(id, idWidth), idWidth) + "  "
	}

	// Nodes, with their CPU and IO use counted from the jobs they run.
	if len(s.Nodes) > 0 {
		add("")
		add(st.bold("NODES"))
		for _, n := range s.Nodes {
			cpu, ioJobs := 0, 0
			for _, v := range running {
				if v.Node != n.ID {
					continue
				}
				if v.Request.Kind == model.IO {
					ioJobs++
				} else {
					cpu += max(v.Request.Weight, 1)
				}
			}
			use := fmt.Sprintf("cpu %d", cpu)
			if n.CPUBudget > 0 {
				use = fmt.Sprintf("cpu %d/%d", cpu, n.CPUBudget)
			}
			state := ""
			switch {
			case n.Lost:
				state = st.paint("31", "LOST, lease expired "+ago(now, n.LastSync))
			case now.Sub(n.LastSync) > 5*time.Second:
				state = st.paint("33", "synced "+ago(now, n.LastSync))
			}
			add("  %s  %-13s %-10s io %-3d %s", padRight(short(n.ID, idWidth), idWidth), n.OS+"/"+n.Arch, use, ioJobs, state)
		}
	}

	// The progress column (real counts a plugin reported, e.g. "tests 37/120") appears once any job has one.
	progWidth := 0
	for _, v := range running {
		if v.Progress != nil {
			progWidth = max(progWidth, min(utf8.RuneCountInString(v.Progress.String()), 18))
		}
	}
	progCol := func(p *model.Progress) string {
		if progWidth == 0 {
			return ""
		}
		text := ""
		if p != nil {
			text = short(p.String(), progWidth)
		}
		return padRight(text, progWidth) + " "
	}

	add("")
	add(st.bold("RUNNING"))
	if len(running) == 0 {
		add(st.dim(voice.Say("  nothing running", "  NOTHING IS RUNNING.")))
	}
	for _, v := range running {
		started := v.SubmittedAt
		if v.StartedAt != nil {
			started = *v.StartedAt
		}
		elapsed := ""
		if !started.IsZero() {
			elapsed = compactDur(now.Sub(started))
		}
		what := string(v.State)
		if v.Phase != "" {
			what = v.Phase
		}
		if v.CancelRequested {
			what += ", cancelling"
		}
		extra := ""
		if len(v.Slots) > 0 {
			refs := make([]string, len(v.Slots))
			for i, sl := range v.Slots {
				refs[i] = sl.String()
			}
			extra += "  " + strings.Join(refs, ",")
		}
		if v.LastOutputAt != nil {
			if quiet := now.Sub(*v.LastOutputAt); quiet >= 30*time.Second {
				extra += "  " + st.paint("33", "quiet "+compactDur(quiet))
			}
		}
		add("  %s  %s %s%7s  %s%s%s", v.ID, st.state(v.State, padRight(short(what, 14), 14)), progCol(v.Progress),
			elapsed, nodeCol(v.Node), short(jobName(v), 60), extra)
	}

	add("")
	add(st.bold("QUEUED"))
	if len(queued) == 0 {
		add(st.dim("  queue empty"))
	}
	for _, v := range queued {
		where := "queued"
		if v.Position != nil {
			where = fmt.Sprintf("#%d", *v.Position+1)
		}
		why := ""
		if v.Waiting != "" {
			why = "  " + st.dim(short(v.Waiting, 70))
		}
		add("  %s  %s %s%7s  %s%s%s", v.ID, st.state(v.State, padRight(where, 14)), progCol(nil),
			compactDur(now.Sub(v.SubmittedAt)), nodeCol(""), short(jobName(v), 60), why)
	}

	if len(s.Pools) > 0 {
		add("")
		add(st.bold("POOLS"))
		names := make([]string, 0, len(s.Pools))
		for name := range s.Pools {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			counts := map[plugin.SlotState]int{}
			leased := 0
			for _, sl := range s.Pools[name].Slots {
				counts[sl.State]++
				if sl.Lease != nil {
					leased++
				}
			}
			parts := []string{fmt.Sprintf("%d free", counts[plugin.SlotReady]), fmt.Sprintf("%d busy", counts[plugin.SlotBusy]-leased)}
			if leased > 0 {
				parts = append(parts, fmt.Sprintf("%d leased", leased))
			}
			if c := counts[plugin.SlotDirty] + counts[plugin.SlotHeal]; c > 0 {
				parts = append(parts, st.paint("33", fmt.Sprintf("%d healing", c)))
			}
			if c := counts[plugin.SlotBroken]; c > 0 {
				parts = append(parts, st.paint("31", fmt.Sprintf("%d broken", c)))
			}
			add("  %-12s %s", name, strings.Join(parts, ", "))
			for i, sl := range s.Pools[name].Slots {
				l := sl.Lease
				if l == nil {
					continue
				}
				idle := "idle " + compactDur(secDur(l.IdleSec))
				if l.Reclaim {
					idle = st.paint("33", idle+", reclaimable")
				}
				add("    %s  %s  held %s  active %s  %s  %s", padRight(fmt.Sprintf("%s/%d", name, i+1), 10),
					st.paint("36", "leased"), compactDur(secDur(l.HeldSec)), compactDur(secDur(l.ActiveSec)), idle,
					short(holderText(l.Holder)+" "+l.Note, 40))
			}
		}
	}

	if len(done) > 0 {
		add("")
		add(st.bold("RECENT"))
		for _, v := range done {
			outcome := string(v.State)
			if v.ExitCode != nil && v.State != model.Succeeded {
				outcome += fmt.Sprintf(" %d", *v.ExitCode)
			}
			took, when := "", ""
			if v.DurationSec != nil {
				took = compactDur(time.Duration(*v.DurationSec * float64(time.Second)))
			}
			if v.FinishedAt != nil {
				when = ago(now, *v.FinishedAt)
			}
			add("  %s  %s %7s  %s %s", v.ID, st.state(v.State, padRight(short(outcome, 14), 14)), took,
				st.dim(padRight(short(when, 12), 12)), short(jobName(v), 60))
		}
	}
	return fitLines(lines, width)
}

func finished(v model.View) time.Time {
	if v.FinishedAt == nil {
		return time.Time{}
	}
	return *v.FinishedAt
}

func pos(v model.View) int {
	if v.Position == nil {
		return 1 << 30
	}
	return *v.Position
}

func lostNote(nodes []server.NodeView, st topStyle) string {
	lost := 0
	for _, n := range nodes {
		if n.Lost {
			lost++
		}
	}
	if lost == 0 {
		return ""
	}
	return " " + st.paint("31", fmt.Sprintf("(%d lost)", lost))
}

func padRight(s string, n int) string {
	if c := utf8.RuneCountInString(s); c < n {
		return s + strings.Repeat(" ", n-c)
	}
	return s
}

// fitLines joins lines, cutting each to width visible columns (ANSI colour codes don't count) so nothing wraps.
func fitLines(lines []string, width int) string {
	var b strings.Builder
	for _, l := range lines {
		if width > 0 {
			l = cutVisible(l, width)
		}
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

func cutVisible(s string, width int) string {
	visible, inEsc := 0, false
	for i, r := range s {
		switch {
		case inEsc:
			if r == 'm' {
				inEsc = false
			}
		case r == '\x1b':
			inEsc = true
		default:
			visible++
			if visible > width {
				out := s[:i]
				if strings.Contains(out, "\x1b[") {
					out += "\x1b[0m"
				}
				return out
			}
		}
	}
	return s
}

// heldFor is how long a hold has lasted: seconds under a minute, then minutes ("45s", "12m", "1h12m").
func heldFor(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	s := d.Round(time.Minute).String()
	return strings.TrimSuffix(s, "0s")
}

// awakeLine is the header's keep-awake line: "awake: held 1h12m for 3 job(s): … (at most until 21:40)". Nothing when
// the daemon is idle and all is well.
func awakeLine(a *model.AwakeStatus, now time.Time) string {
	if a == nil {
		return ""
	}
	switch a.State {
	case "held":
		line := "awake: held"
		if a.Since != nil {
			line += " " + heldFor(now.Sub(*a.Since))
		}
		if a.Reason != "" {
			line += " for " + a.Reason
		}
		if a.Until != nil {
			line += " (at most until " + a.Until.Local().Format("15:04") + ")"
		}
		return line
	case "capped":
		return "awake: released at keep_awake_max_hours; the machine may sleep"
	case "failed", "unsupported":
		return "awake: cannot hold this machine awake: " + a.Error
	}
	return ""
}
